package model

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/formatter"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/httpx"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

const defaultZhipuBaseURL = "https://open.bigmodel.cn/api/paas/v4"

// ZhipuConfig configures the Zhipu (GLM) Chat Completions adapter.
type ZhipuConfig struct {
	APIKey        string
	SecretAPIKey  SecretStr // Preferred over APIKey.
	Model         string
	BaseURL       string // Complete API prefix, including /api/paas/v4; not a full chat URL.
	HTTPClient    *http.Client
	ClientOptions *ClientOptions
}

// ZhipuChatModel is the Zhipu AI (GLM) chat model. It talks to the
// OpenAI-compatible endpoint of the BigModel Open Platform, so GLM is reachable
// without the vendor SDK.
type ZhipuChatModel struct {
	apiKey         string
	baseURL        string
	model          string
	defaultHeaders map[string]string
	httpClient     *http.Client
}

// NewZhipuChatModel creates a GLM adapter for a caller-supplied model ID.
func NewZhipuChatModel(cfg *ZhipuConfig) (*ZhipuChatModel, error) {
	if cfg == nil {
		return nil, fmt.Errorf("zhipu: config is required")
	}
	key := ResolveAPIKey(cfg.APIKey, cfg.SecretAPIKey)
	if key == "" {
		return nil, fmt.Errorf("zhipu: APIKey is required")
	}
	if cfg.Model == "" {
		return nil, fmt.Errorf("zhipu: Model is required")
	}
	base := cfg.BaseURL
	if base == "" {
		base = defaultZhipuBaseURL
	}
	// Own the map so later caller configuration changes cannot race with calls.
	var headers map[string]string
	if cfg.ClientOptions != nil {
		headers = make(map[string]string, len(cfg.ClientOptions.DefaultHeaders))
		for k, v := range cfg.ClientOptions.DefaultHeaders {
			headers[http.CanonicalHeaderKey(k)] = v
		}
	}
	return &ZhipuChatModel{
		apiKey: key, model: cfg.Model, baseURL: strings.TrimRight(base, "/"),
		defaultHeaders: headers, httpClient: defaultHTTPClient(cfg.HTTPClient, cfg.ClientOptions),
	}, nil
}

// zhipuThinkingPolicy describes whether the GLM API accepts the thinking field.
type zhipuThinkingPolicy int

const (
	// zhipuThinkingAlways: the model always thinks; enabling is a no-op and
	// disabling must fail instead of being silently ignored.
	zhipuThinkingAlways zhipuThinkingPolicy = iota + 1
	// zhipuThinkingOptional: the model accepts thinking.type enabled/disabled.
	zhipuThinkingOptional
	// zhipuThinkingUnsupported: the model rejects the field; it is omitted.
	zhipuThinkingUnsupported
)

// zhipuGLMVersion returns the GLM family version of a model ID. Deployment
// aliases without a glm-<major>[.<minor>] prefix report ok=false. A suffix
// without a dot (for example glm-4-flash) keeps minor zero.
func zhipuGLMVersion(model string) (major, minor int, ok bool) {
	rest, found := strings.CutPrefix(strings.ToLower(model), "glm-")
	if !found || rest == "" {
		return 0, 0, false
	}
	digits := func(s string) int {
		end := 0
		for end < len(s) && s[end] >= '0' && s[end] <= '9' {
			end++
		}
		return end
	}
	end := digits(rest)
	if end == 0 {
		return 0, 0, false
	}
	major, err := strconv.Atoi(rest[:end])
	if err != nil {
		return 0, 0, false
	}
	rest = rest[end:]
	if strings.HasPrefix(rest, ".") {
		rest = rest[1:]
		end = digits(rest)
		if end > 0 {
			minor, err = strconv.Atoi(rest[:end])
			if err != nil {
				return 0, 0, false
			}
		}
	}
	return major, minor, true
}

// zhipuThinkingPolicyFor mirrors the upstream Python adapter: GLM-5.3/5.4
// always think, models older than GLM-4.5 omit the field, and everything else
// (including aliases of unknown version) keeps the toggle.
func zhipuThinkingPolicyFor(model string) zhipuThinkingPolicy {
	major, minor, ok := zhipuGLMVersion(model)
	if !ok {
		return zhipuThinkingOptional
	}
	if major == 5 && (minor == 3 || minor == 4) {
		return zhipuThinkingAlways
	}
	if major < 4 || (major == 4 && minor < 5) {
		return zhipuThinkingUnsupported
	}
	return zhipuThinkingOptional
}

// zhipuAcceptsReasoningEffort reports whether reasoning_effort is forwarded;
// the field exists from GLM-5.2 onwards.
func zhipuAcceptsReasoningEffort(model string) bool {
	major, minor, ok := zhipuGLMVersion(model)
	return ok && (major > 5 || (major == 5 && minor >= 2))
}

// request builds the shared Chat Completions body after applying GLM's request
// restrictions. It must not mutate the caller's CallOptions slices.
func (m *ZhipuChatModel) request(msgs []*message.Msg, stream bool, opts []CallOption) (*openAIChatRequest, error) {
	if len(msgs) == 0 {
		return nil, fmt.Errorf("zhipu: msgs must not be empty")
	}
	var o CallOptions
	for _, opt := range opts {
		opt(&o)
	}

	policy := zhipuThinkingPolicyFor(m.model)
	switch policy {
	case zhipuThinkingAlways:
		if o.ThinkingEnable != nil && !*o.ThinkingEnable {
			return nil, fmt.Errorf("zhipu: model %q always thinks and does not support disabling it; use WithReasoningEffort to control depth", m.model)
		}
	case zhipuThinkingUnsupported:
		// Older GLM models reject the field entirely.
		o.ThinkingEnable = nil
	}
	if !zhipuAcceptsReasoningEffort(m.model) {
		o.ReasoningEffort = nil
	}
	normalizeZhipuToolChoice(&o)

	messages, err := convertMessagesWithFormatter(msgs, &formatter.OpenAIFormatter{
		SupportsThinking:         true,
		SupportedInputMediaTypes: []string{"image/jpeg", "image/png"},
	})
	if err != nil {
		return nil, fmt.Errorf("zhipu: %w", err)
	}

	profile := openAIChatRequestProfile{reasoningEffort: zhipuAcceptsReasoningEffort(m.model)}
	if policy != zhipuThinkingUnsupported {
		profile.thinking = openAIThinkingObject
	}
	r := newOpenAIChatRequest(m.model, messages, &o, stream, profile)
	return &r, nil
}

// normalizeToolChoice adapts tool selection to the GLM API, which only accepts
// "auto": required and named choices become auto, "none" drops the tools, and
// a ToolChoice.Tools whitelist filters the schema list.
func normalizeZhipuToolChoice(o *CallOptions) {
	if o.ToolChoice == nil {
		return
	}
	if len(o.Tools) == 0 {
		o.ToolChoice = nil
		return
	}
	if o.ToolChoice.Mode == "none" {
		o.Tools = nil
		o.ToolChoice = nil
		return
	}
	if len(o.ToolChoice.Tools) > 0 {
		allowed := make(map[string]struct{}, len(o.ToolChoice.Tools))
		for _, name := range o.ToolChoice.Tools {
			allowed[name] = struct{}{}
		}
		filtered := make([]ToolSchema, 0, len(o.Tools))
		for _, tool := range o.Tools {
			if _, ok := allowed[tool.Function.Name]; ok {
				filtered = append(filtered, tool)
			}
		}
		o.Tools = filtered
		if len(o.Tools) == 0 {
			o.ToolChoice = nil
			return
		}
	}
	o.ToolChoice = &ToolChoice{Mode: "auto"}
}

func (m *ZhipuChatModel) headers() map[string]string {
	return mergeHeaders(map[string]string{
		"Content-Type": "application/json", "Authorization": "Bearer " + m.apiKey,
	}, m.defaultHeaders)
}

// Chat generates a buffered GLM response.
func (m *ZhipuChatModel) Chat(ctx context.Context, msgs []*message.Msg, opts ...CallOption) (*ChatResponse, error) {
	r, err := m.request(msgs, false, opts)
	if err != nil {
		return nil, err
	}
	var parsed openAIChatResponse
	if err := httpx.DoJSONRequest(ctx, m.httpClient, http.MethodPost, m.baseURL+"/chat/completions", r, &parsed, m.headers()); err != nil {
		return nil, fmt.Errorf("zhipu: %w", err)
	}
	response, err := parseOpenAIResponse(&parsed, msgs)
	if err != nil {
		return nil, fmt.Errorf("zhipu: %w", err)
	}
	return response, nil
}

// ChatStream emits deltas followed by an assembled IsLast response. Consumers
// must check each response's Error and ctx.Err() when the channel closes.
func (m *ZhipuChatModel) ChatStream(ctx context.Context, msgs []*message.Msg, opts ...CallOption) (<-chan ChatResponse, error) {
	r, err := m.request(msgs, true, opts)
	if err != nil {
		return nil, err
	}
	streamCtx, cancel := context.WithCancel(ctx)
	sse, err := httpx.DoSSERequest(streamCtx, m.httpClient, http.MethodPost, m.baseURL+"/chat/completions", r, m.headers())
	if err != nil {
		cancel()
		return nil, fmt.Errorf("zhipu: %w", err)
	}
	out := make(chan ChatResponse, 16)
	go func() {
		// Release the HTTP reader even if processing ends before the server
		// closes its response (for example on [DONE] or malformed JSON).
		defer cancel()
		processOpenAIStream(streamCtx, sse, out)
	}()
	return out, nil
}

// CountTokens estimates input tokens; it does not report provider usage.
func (m *ZhipuChatModel) CountTokens(msgs []*message.Msg, tools []ToolSchema) int {
	return countTokensByBytes(msgs, tools)
}

// ModelName reports the configured model for model-card and usage lookups.
func (m *ZhipuChatModel) ModelName() string { return m.model }

// DisableThinkingOptions supplies the structured-output fallback toggle. Models
// that always think or reject the field get no no-think rung.
func (m *ZhipuChatModel) DisableThinkingOptions() []CallOption {
	if zhipuThinkingPolicyFor(m.model) != zhipuThinkingOptional {
		return nil
	}
	return []CallOption{WithThinkingDisabled()}
}
