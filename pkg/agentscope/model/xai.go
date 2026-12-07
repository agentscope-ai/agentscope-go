package model

import (
	"context"
	"fmt"
	"net/http"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/httpx"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

const defaultXAIBaseURL = "https://api.x.ai"

// XAIChatModel wraps the xAI/Grok API (OpenAI-compatible).
type XAIChatModel struct {
	apiKey         string
	baseURL        string
	model          string
	defaultHeaders map[string]string
	httpClient     *http.Client
}

// XAIConfig configures XAIChatModel.
type XAIConfig struct {
	APIKey        string
	SecretAPIKey  SecretStr // Preferred over APIKey. Use model.NewSecretStr(key).
	BaseURL       string
	Model         string
	HTTPClient    *http.Client
	ClientOptions *ClientOptions
}

// NewXAIChatModel creates a ChatModel backed by xAI/Grok.
func NewXAIChatModel(cfg XAIConfig) (*XAIChatModel, error) { //nolint:gocritic // stable API: value receiver for backward compat
	apiKey := ResolveAPIKey(cfg.APIKey, cfg.SecretAPIKey)
	if apiKey == "" {
		return nil, fmt.Errorf("xai: APIKey is required")
	}
	if cfg.Model == "" {
		return nil, fmt.Errorf("xai: Model is required")
	}
	base := cfg.BaseURL
	if base == "" {
		base = defaultXAIBaseURL
	}
	var defHeaders map[string]string
	if cfg.ClientOptions != nil {
		defHeaders = cfg.ClientOptions.DefaultHeaders
	}
	return &XAIChatModel{
		apiKey:         apiKey,
		baseURL:        base,
		model:          cfg.Model,
		defaultHeaders: defHeaders,
		httpClient:     defaultHTTPClient(cfg.HTTPClient, cfg.ClientOptions),
	}, nil
}

// xAIRequestProfile is the xAI OpenAI-compatible wire shape: the common
// profile plus the xAI-specific usage adjustment handled in response parsing.
func xAIRequestProfile() openAIChatRequestProfile { return openAIChatRequestProfile{} }

// Chat implements the ChatModel interface.
func (m *XAIChatModel) Chat(ctx context.Context, msgs []*message.Msg, opts ...CallOption) (*ChatResponse, error) {
	if len(msgs) == 0 {
		return nil, fmt.Errorf("xai: msgs must not be empty")
	}

	callOpts := &CallOptions{}
	for _, opt := range opts {
		opt(callOpts)
	}

	messages, err := convertMessagesToOpenAI(msgs)
	if err != nil {
		return nil, fmt.Errorf("xai: %w", err)
	}

	reqBody := newOpenAIChatRequest(m.model, messages, callOpts, false, xAIRequestProfile())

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
		return nil, fmt.Errorf("xai: %w", err)
	}

	// Upstream #2461: xAI completion_tokens exclude reasoning tokens.
	return parseOpenAIResponseCfg(&parsed, msgs, true)
}

// ChatStream implements streaming chat via SSE.
func (m *XAIChatModel) ChatStream(ctx context.Context, msgs []*message.Msg, opts ...CallOption) (<-chan ChatResponse, error) {
	if len(msgs) == 0 {
		return nil, fmt.Errorf("xai: msgs must not be empty")
	}

	callOpts := &CallOptions{}
	for _, opt := range opts {
		opt(callOpts)
	}

	messages, err := convertMessagesToOpenAI(msgs)
	if err != nil {
		return nil, fmt.Errorf("xai: %w", err)
	}

	reqBody := newOpenAIChatRequest(m.model, messages, callOpts, true, xAIRequestProfile())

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
		return nil, fmt.Errorf("xai: %w", err)
	}

	outCh := make(chan ChatResponse, 16)
	go processOpenAIStreamCfg(ctx, sseCh, outCh, true)
	return outCh, nil
}

// CountTokens estimates token count.
func (m *XAIChatModel) CountTokens(msgs []*message.Msg, tools []ToolSchema) int {
	return countTokensByBytes(msgs, tools)
}
