# Model Providers

The adapters below implement the `ChatModel` interface with `Chat`, `ChatStream`, and `CountTokens`.

## Configuration Pattern

Every provider follows the same pattern:

```go
cm, err := model.NewXxxChatModel(model.XxxConfig{
    APIKey: "...",
    Model:  "model-name",
    // Optional:
    ClientOptions: &model.ClientOptions{
        Timeout:        120 * time.Second,
        DefaultHeaders: map[string]string{"X-Custom": "value"},
        Transport:      customTransport, // for proxy
    },
})
// Note: Anthropic, OpenAI Responses, Volcengine and MiniMax take pointer configs.
```

## Providers

### OpenAI

```go
cm, _ := model.NewOpenAIChatModel(model.OpenAIConfig{
    APIKey: os.Getenv("OPENAI_API_KEY"),
    Model:  "gpt-4o",
})
```

Models: `gpt-4o`, `gpt-4o-mini`, `gpt-4.1`, `gpt-4.1-mini`, `gpt-4.1-nano`, `gpt-5.4`, `gpt-5.5`, `gpt-audio-mini`, `o3`, `o4-mini`

Set `Detail` on each image that needs a specific level of detail. For example,
to request a closer look at a scanned page while leaving other images at the
model default, include this block in the user message:

```go
page := message.DataBlock{
    Type:   "data",
    Source: message.URLSource{Type: "url", URL: "https://example.com/page.png", MediaType: "image/png"},
    Detail: "high",
}
```

The default `OpenAIChatModel` formatter sends nonempty values as
`image_url.detail` for URL and base64 images in both `Chat` and `ChatStream`,
including when you set a custom `BaseURL`. The endpoint validates the value.
Other adapters, including OpenAI Responses, keep their existing output.
If you supply `OpenAIConfig.Formatter`, it controls the output. To opt in
with `formatter.NewOpenAIFormatter()`, set `SupportsImageDetail = true`.

Saved messages omit empty values. Older AgentScope Go versions can read
messages containing `detail` but drop the field when saving them again.

Both `Chat` and `ChatStream` return message-formatting errors before sending
an HTTP request. Unsupported input such as base64 `audio/ogg`, or an error
from `OpenAIConfig.Formatter`, no longer silently converts the entire history
to plain text. Wrapped errors preserve the original cause for `errors.Is`.
The same policy applies to DashScope, DeepSeek, Moonshot, OpenAI-compatible
Ollama, xAI and Volcengine, which share the conversion helper. Correct or
remove the unsupported input before retrying; the adapters do not rewrite
stored history on a formatting failure.

Buffered Chat Completions responses now retain the normalized `StopReason`
(v2.0.12 O1 fix), matching the existing streaming path. For example,
`finish_reason: "length"` becomes `model.StopReasonLength`; stop, tool calls,
and content filtering are distinguished as well. Missing/null/empty reasons
stay empty, while unknown nonempty reasons are preserved by the existing
normalizer. Partial content, tool calls, and usage remain available; reporting
the reason does not itself add retry or continuation behavior.
Existing StopReason-aware consumers can now act on buffered results, including
fork-summary and usage-aware structured-response truncation guards; tracing
also receives the actual reason. Other consumers may still accept partial
output unless they explicitly check for it.

The shared parser serves OpenAI, DashScope, DeepSeek, Moonshot, the
OpenAI-compatible Ollama adapter, xAI, and Volcengine. Tests cover
buffered/streamed agreement and retain provider-specific usage accounting.
Responses API and native Ollama use
separate implementations. These checks use local HTTP fixtures, not live
provider calls. See the [OpenAI finish-reason reference](https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create).

When a Chat Completions response contains non-empty `message.refusal` or a
streaming `delta.refusal`, the refusal is retained as assistant text. Within
each response or chunk, ordinary content precedes refusal text. `ChatResponse`
sets `Metadata["openai.refusal"]` to `true` on a refusal-bearing delta and on
the final response if any refusal was seen, including a final stream error.
The provider's normalized finish reason is unchanged. The marker is specific
to `ChatResponse`; `ToMsg` does not copy response metadata. The shared parser
applies this behavior when compatible providers send the same field; missing,
null, empty and non-string values are ignored.

### OpenAI Responses API

```go
cm, _ := model.NewOpenAIResponseModel(&model.OpenAIResponseConfig{
    APIKey:          os.Getenv("OPENAI_API_KEY"),
    Model:           "gpt-4.1",
    ReasoningEffort: "high",
})
```

Uses the Responses API (`/v1/responses`) instead of Chat Completions. Default timeout is 5 minutes for long reasoning tasks.

The provider now uses `formatter.OpenAIResponseFormatter` for input conversion.
`Format` and `FormatMultiAgent` emit the same ordered input items as model
requests: complete `responses_item` reasoning metadata (including encrypted
content, with null map fields omitted), native tool-result images, hints as
user segments in place, and original call-ID mapping across messages. The
formatter's existing media filter and sender policy remain available; it still
skips system messages, while the provider separately extracts instructions.
Legacy `reasoning_item_id` references remain supported, including when that
history is sent through the provider.

For callers inspecting formatter maps, a single-text segment now has string
`content`; multimodal/multiple-part segments use arrays. Text is flushed at
tool/reasoning/hint boundaries instead of collected at the start of a turn.
Empty messages produce empty string content, and otherwise unsupported turns
use the provider's existing content-omitted placeholder. Tool results inherit
the preceding call's original ID unless valid explicit result metadata
supplies one. Missing, empty or non-string call-ID metadata falls back to the
block ID. Consumers should read the ordered items and support both content
shapes. Public interfaces are unchanged. These are conversion fixtures, not
new live-provider acceptance claims.

Both `Chat` and `ChatStream` preserve direct `DataBlock` images as
`input_image` parts, using the original URL or a base64 data URL. A
`HintBlock` becomes user input at its position in the history, including
when attached to an assistant message; string hints and ordered text/image
block lists are supported. Other media and unsupported hint block types
are skipped. A turn with no replayable content keeps the existing
content-omitted placeholder.

For messages, hints and tool results, a `message.DataBlock` value can carry
a URL or base64 image source as a value or a non-nil pointer. Supported
images in pointer-backed sources now reach the provider as `input_image`
parts. To keep a request text-only, remove the image blocks or replace them
with text. These conversions are covered by offline formatter tests. The
request tests use local HTTP fixtures.

To select a specific function from the supplied tools, use
`model.WithToolChoice(&model.ToolChoice{Mode: "get_weather"})`. Both `Chat`
and `ChatStream` encode this as
`{"type":"function","name":"get_weather"}` in `tool_choice`, keeping
all supplied tool definitions. The `auto`, `none` and `required` modes stay
strings; an unset tool choice stays omitted. This fix does not add tool-name
validation or support for `ToolChoice.Tools` filtering to the Responses
adapter. Request serialization is covered by local HTTP fixtures; live
provider behavior has not been tested.

Responses function calls carry an item `id` and a separate `call_id`.
`ToolCallBlock.ID` remains the item ID used by agent execution, events and
stored tool results. The adapter preserves a nonempty string `call_id` in
`ToolCallBlock.Extra["call_id"]` in both call paths. Streaming argument
fragments still correlate through `item_id`; a completed function-call
item can supply the call ID if the initial item omitted it.

When replaying foreign tool calls, the adapter and public formatter omit the
optional function-call item `id` unless it starts with `fc`. The tool ID remains
available as `call_id` (or its explicit metadata override); stored history is
unchanged. This keeps other providers' tool IDs out of the Responses item-ID
field without renaming the call/result correlation IDs.

When replaying history, the adapter uses that original call ID for the
function call and its later results. A result's explicit nonempty string
`Metadata["call_id"]` takes precedence over the preceding call's mapping;
without either, the result's existing ID is used. Old histories and
compatible responses without valid call-ID metadata retain the previous
fallback. Existing metadata fields survive JSON message serialization;
previously discarded IDs cannot be recovered from old checkpoints. This
fix does not add server-side history continuation. Tests use local HTTP
fixtures, not live-provider acceptance checks.

A response whose `status` is not `completed` (for example `incomplete` at
`max_output_tokens`, or `failed`) keeps its content, ID and usage and reports
the status on `ChatResponse.Error`, from `Chat` and on the final `ChatStream`
response. A stream ends at `response.completed`, `response.incomplete` or
`response.failed`. A response without a `status` is treated as complete.

### Anthropic

```go
cm, _ := model.NewAnthropicChatModel(&model.AnthropicConfig{
    APIKey:          os.Getenv("ANTHROPIC_API_KEY"),
    Model:           "claude-sonnet-4-20250514",
    MaxOutputTokens: 4096,
})
```

Models: `claude-opus-4-5`, `claude-opus-4-6`, `claude-opus-4-7`, `claude-opus-4-8`, `claude-sonnet-4-5` (deprecated), `claude-sonnet-4-6`, `claude-haiku-4-5`

Extended thinking: `model.WithThinking(true, 10000)` enables thinking with a 10K token budget.

For models supporting manual extended thinking, the automatic budget is half
of the effective output limit, rounded down, with a minimum of 1024 tokens.
With default configuration, `WithThinking(true, 0)` therefore sends
`max_tokens: 2048` and `budget_tokens: 1024` (v2.0.12 A4 fix).
An explicit positive thinking budget below 1024 is rejected before HTTP dispatch.

A configured/default output limit may grow when it cannot fit the thinking
budget: the request limit becomes budget plus 1024 tokens of answer headroom.
Limits that already fit are retained. An explicit per-call `WithMaxTokens(n)`
is a hard ceiling and is never increased: budget must be strictly below it,
or the call fails locally. For example, an automatic budget fits a per-call
limit of 1025 as 1024 thinking tokens plus one token of remaining output;
a per-call limit of 1024 is rejected. Integer-overflowing growth is rejected.
The configured model limit is not mutated, and calls without thinking or with
thinking disabled retain their existing behavior.

These rules concern the manual `thinking.type: "enabled"` mode, used for Claude
4.6 and earlier and for unrecognized model IDs. Claude 4.7 and later reject that
mode, so for those model IDs `WithThinking(true, n)` sends
`thinking: {"type":"adaptive","display":"summarized"}` without `budget_tokens`.
The budget is not forwarded: a positive `n` is still checked against the 1024
minimum and still grows a configured/default output limit as described above,
while a per-call `WithMaxTokens` is sent unchanged.
See [Anthropic's budget constraints](https://platform.claude.com/docs/en/build-with-claude/extended-thinking#budget-rules-and-tuning).
The automatic floor and answer headroom are informed by the
[Python thinking policy](https://github.com/agentscope-ai/agentscope/blob/d74b833943d84ba8e6b8440b0fd4d46bcdc59569/src/agentscope/model/_anthropic/_model.py#L211-L244).
Go deliberately validates small explicit budgets locally, grows an insufficient
configured/default limit for its automatic budget, and preserves an explicit
per-call ceiling rather than forwarding an invalid request. MiniMax's adaptive
thinking policy is separate and unchanged. Validation uses local wire fixtures,
not live model calls.


Anthropic responses retain `redacted_thinking` blocks (including their opaque
`data`) and thinking signatures in both buffered and streamed calls. Empty
thinking text with a nonempty signature is retained when formatting history;
empty unsigned thinking and empty text remain filtered. Return these blocks
unchanged when continuing tool use. This change is in v2.0.12,
with local wire-fixture coverage; no live API validation is claimed.

The preservation follows the
[Python Anthropic formatter](https://github.com/agentscope-ai/agentscope/blob/d74b833943d84ba8e6b8440b0fd4d46bcdc59569/src/agentscope/formatter/_anthropic_formatter.py).
Go uses its existing `RedactedThinkingBlock` and `ThinkingBlock.Extra` signature
field rather than Python's thinking-block attributes. Existing nonempty unsigned
thinking behavior is unchanged; no new signature validation is introduced.

When tools are provided, `WithToolChoice(&model.ToolChoice{Mode: "none"})`
explicitly sends `tool_choice: {"type":"none"}` for Anthropic and the shared
MiniMax Messages request builder. This fix (v2.0.12) keeps the tool definitions
in the request while disabling model-side tool selection for that call. Unset
choice still leaves the provider default; without tools, the existing builder
continues to omit tool choice. Tool execution permissions remain separate.

The mapping follows the
[Python Anthropic tool-choice conversion](https://github.com/agentscope-ai/agentscope/blob/d74b833943d84ba8e6b8440b0fd4d46bcdc59569/src/agentscope/model/_anthropic/_model.py#L719-L724)
and [Anthropic's tool-choice contract](https://platform.claude.com/docs/en/agents-and-tools/tool-use/define-tools#forcing-tool-use).
[MiniMax documents tool-choice compatibility](https://platform.minimax.io/docs/api-reference/text-anthropic-api#supported-parameters).
Local fixtures verify request serialization for both providers; live-provider
acceptance and model behavior have not been tested.

### DashScope (Alibaba Qwen)

```go
cm, _ := model.NewDashScopeChatModel(model.DashScopeConfig{
    APIKey:  os.Getenv("DASHSCOPE_API_KEY"),
    BaseURL: os.Getenv("DASHSCOPE_BASE_URL"), // optional override
    Model:   "qwen-plus",
})
```

Models: `qwen-long`, `qwen-plus`, `qwen3.5-omni-plus`, `qwen3.5-plus`, `qwen3.6-max-preview`, `qwen3.6-plus`, `qwen3.7-max`, `qwen3.7-plus`

GLM models via DashScope: `glm-5.2` and `glm-5.3`. Use the native
[Zhipu adapter](#zhipu-glm) for GLM-specific request rules.

### DeepSeek

```go
cm, _ := model.NewDeepSeekChatModel(model.DeepSeekConfig{
    APIKey: os.Getenv("DEEPSEEK_API_KEY"),
    Model:  "deepseek-chat",
})
```

Models: `deepseek-chat`, `deepseek-reasoner`, `deepseek-v4-flash`, `deepseek-v4-pro`

#### DeepSeek thinking (v2.0.12)

In both `Chat` and `ChatStream`, `model.WithThinking(true, 0)` sends
`thinking.type = "enabled"`. `model.WithThinking(false, 0)` or
`model.WithThinkingDisabled()` sends `"disabled"`. Leaving the option unset
omits `thinking` and uses the provider default. The adapter ignores the budget
argument, including positive values; use zero for the toggle.

### Google Gemini

```go
cm, _ := model.NewGeminiChatModel(model.GeminiConfig{
    APIKey: os.Getenv("GEMINI_API_KEY"),
    Model:  "gemini-2.5-flash",
})
```

Models: `gemini-2.5-flash`, `gemini-2.5-pro`, `gemini-3-flash-preview`, `gemini-3.1-pro-preview`

Gemini preserves provider-issued tool-call IDs and replays the same ID on
`functionCall` and `functionResponse`. When the provider omits the ID, the adapter
generates one. For a stored reply with text, calls, and results, the adapter sends
model text and calls in order, then sends consecutive results as user content.
Later model text starts a new model entry. Any call's thought signature stays on
its original call part. This projection leaves the stored reply intact.
The adapter targets the Gemini Developer API. Custom `BaseURL` endpoints must
accept these ID fields; Vertex-style endpoint compatibility is not guaranteed.
When tools are supplied, `model.WithToolChoice` maps to
`tool_config.function_calling_config` (`"none"` -> `"NONE"`, `"auto"` ->
`"AUTO"`, `"required"` / named tool -> `"ANY"`, with a `Tools` whitelist or the
named tool in `allowed_function_names`). In the default and `"auto"` modes a
`Tools` whitelist filters the declared functions and the call stays optional.
The attempts of `model.GenerateStructuredOutput` that require a tool call force
it on Gemini too; when Gemini answers a forced call with HTTP 400, which it may
do for a large or deeply nested schema, the next attempt uses `"auto"`.

#### Gemini thinking (v2.0.12)

Both `Chat` and `ChatStream` send explicit thinking options. Leaving thinking
unset omits `thinkingConfig` and retains the provider default. For budget-era
models, `model.WithThinking(true, 2048)` sends `includeThoughts: true` with a
2048-token budget; a nonpositive option budget uses 1024. `WithThinkingDisabled()`
or `WithThinking(false, 0)` sends `includeThoughts: false` and budget 0. Models
that cannot disable thinking may reject this request; leaving the option unset
is the default-compatible path.

The adapter recognizes exactly `gemini-4-argon` and `gemini-4-carbon`, including
the last segment of qualified model names, as level-based models:

```go
levelModel, err := model.NewGeminiChatModel(model.GeminiConfig{
    APIKey: os.Getenv("GEMINI_API_KEY"),
    Model:  "gemini-4-argon",
})
if err != nil {
    return err
}
resp, err := levelModel.Chat(ctx, msgs,
    model.WithThinking(true, 0),
    model.WithThinkingLevel("medium"), // sent as MEDIUM
)
```

`WithThinkingLevel` accepts `LOW`, `MEDIUM`, or `HIGH` case-insensitively. It does
not set the enable flag and can be used alone to retain the model's thought-output
default. Enabling without a level leaves the provider's level default. Disabling
alone sends only `includeThoughts: false`; an explicitly supplied level is retained
even alongside false, matching Python. This controls thought output and does not
establish that the model stops internal reasoning.

Invalid levels, any level on other Gemini models, and any nonnil budget on
Argon/Carbon return an error before HTTP dispatch. `WithThinking(true, 0)` leaves
the budget unset and is therefore valid for Argon/Carbon. Existing option
composition retains a previously set positive budget, so use a fresh option set
when switching to a level-based model. Other providers ignore `WithThinkingLevel`.

This follows [Python AgentScope at `3fef100e`](https://github.com/agentscope-ai/agentscope/blob/3fef100e/src/agentscope/model/_gemini/_model.py)
and the accepted [RFC #164](https://github.com/agentscope-ai/agentscope-go/issues/164#issuecomment-6906991883).
The adapter-local gate does not use model cards. Python's Gemini 4 output-token
cap and sampling filtering, Gemini structured-output thinking fallback, and thought
signature round-trips are separate work. Validation uses local HTTP fixtures,
not live Gemini calls.

### Ollama (Local)

```go
cm, _ := model.NewOllamaChatModel(model.OllamaConfig{
    BaseURL:     "http://localhost:11434", // default
    Model:       "llama4",
    ContextSize: 8192, // the server's num_ctx; not sent to the server
})
```

No API key required. Models: `deepseek-r1-14b`, `llama4`, `qwen3-14b`, `qwen3.5-9b`

`ContextSize` tells context compression the window the server runs with; see
[edge deployment](edge-deployment.md#match-the-agents-context-size-to-the-servers-window).

Thinking models return their reasoning as thinking blocks when Ollama sends
it in the `reasoning` field (Ollama 0.11 or later). The adapter sends no think
control, so the server default applies. From Ollama 0.12.4, models such as
`qwen3` and `deepseek-r1` think by default. Ollama 0.11 to 0.12.3 fill the
field only for models such as `gpt-oss`; other models' reasoning stays inline
in the text. `model.WithSeed` is sent as `seed`.

A separate adapter talks to Ollama's native `/api/chat` endpoint:

```go
cm, _ := model.NewOllamaNativeChatModel(model.OllamaNativeConfig{
    BaseURL: "http://localhost:11434", // default
    Model:   "llama4",
    NumCtx:  8192, // sent as options.num_ctx on every request
})
```

`NumCtx` sizes the server's window per request and is also reported through
`ContextSizer`, so context compression aligns with the server without a
Modelfile. The native adapter also maps `model.WithThinking` to the `think`
toggle, supports native structured output via `model.WithResponseFormat`
(`"json"` or an embedded schema object), and reports usage from the server's
actual token counts. Tool calling is supported: `model.WithTools` maps to the
native `tools` field; `model.WithToolChoice` has no native counterpart, so
`Mode: "none"` omits `tools` without logging a warning, a `Tools` whitelist
filters the sent tools, and other non-default modes are ignored with a
warning.

If neither of the first two [structured output](#structured-output) attempts
yields usable JSON and the failure permits a retry, `model.GenerateStructuredOutput`
sends `think: false` on its next native `/api/chat` request. The option applies
only to that request. The selected Ollama model determines whether thinking
can be disabled.

### Moonshot (Kimi)

```go
cm, _ := model.NewMoonshotChatModel(model.MoonshotConfig{
    APIKey: os.Getenv("MOONSHOT_API_KEY"),
    Model:  "kimi-k2.6",
})
```

Models: `kimi-k2.5`, `kimi-k2.6`, `kimi-k3`, `moonshot-v1-8k`, `moonshot-v1-32k`, `moonshot-v1-128k`

**Kimi K3** — Latest Kimi model with 256K context, 64K output. Supports text, vision (JPEG/PNG/GIF/WebP), video (MP4), and extended thinking.

Moonshot uses the same [thinking options](#deepseek-thinking-v2012) as
DeepSeek. The Kimi K3 IDs `kimi-k3`, `kimi-k3.1-pro` and
`kimi-k3.1-pro-highspeed` always omit the switch because thinking is always
enabled.

### xAI (Grok)

```go
cm, _ := model.NewXAIChatModel(model.XAIConfig{
    APIKey: os.Getenv("XAI_API_KEY"),
    Model:  "grok-3",
})
```

Models: `grok-3`, `grok-3-fast`, `grok-3-mini`, `grok-4.3`

### Zhipu (GLM)

```go
cm, err := model.NewZhipuChatModel(&model.ZhipuConfig{
    SecretAPIKey: model.NewSecretStr(os.Getenv("ZHIPU_API_KEY")),
    Model:        "glm-4.6",
})
```

The default API prefix is `https://open.bigmodel.cn/api/paas/v4`; the adapter
appends `/chat/completions`. A custom `BaseURL` is the complete prefix with an
optional trailing slash, not the full chat URL. Bearer API-key authentication is
used; `SecretAPIKey` takes precedence over `APIKey`. `HTTPClient` and
`ClientOptions` follow the shared configuration rules.

Both `Chat` and `ChatStream` support text, tool calls and GLM reasoning output.
Image input (`image/jpeg`, `image/png`) is formatted for vision models such as
`glm-5.4`; GLM accepts images only in user messages, and text-only models keep
rejecting them at the API. Options map as follows:

| Call option | GLM request |
|---|---|
| Thinking unset | Omit `thinking`; use the provider default |
| `WithThinking(true, 0)` / `WithThinking(false, 0)` | `thinking.type = "enabled"` / `"disabled"` on GLM-4.5 and newer |
| Thinking toggle before GLM-4.5 | Omit `thinking`; those models reject the field |
| Disabling thinking on GLM-5.3/5.4 | Rejected by the adapter; those models always think |
| `WithReasoningEffort("high")` | Top-level `reasoning_effort`, forwarded from GLM-5.2 onwards only |
| `WithMaxTokens(n)` | `max_tokens` |
| Temperature, top-p | Corresponding OpenAI-compatible fields |
| Tools / tool choice | `tools` plus `tool_choice: "auto"` |

GLM accepts only `tool_choice: "auto"`: `required` and named modes are
downgraded to `auto`, `none` drops the tool schemas, and `ToolChoice.Tools`
filters the schema list before sending. Positive thinking budgets are not
mapped. Reasoning content (`reasoning_content`) becomes `ThinkingBlock`s, and
GLM's `finish_reason: "sensitive"` normalizes to `model.StopReasonContentFilter`.
`CountTokens` remains an estimate.

`ModelName` reports the configured model, so context-size lookups use the bundled
`zhipu` model cards (`glm-4.6`, `glm-5.2`, `glm-5.3`, `glm-5.4`). Streams emit
deltas followed by an assembled `IsLast` response; inspect each chunk's `Error`
and check `ctx.Err()` after channel closure. Do not append final assembled text
to the deltas again.

This slice does not add `provider: zhipu` to the credential/app factory. Adapter
tests use local HTTP/SSE fixtures; they do not establish live BigModel
compatibility.

### Volcengine Ark

Available since v2.0.12, through direct Go construction:

```go
cm, err := model.NewVolcengineChatModel(&model.VolcengineConfig{
    SecretAPIKey: model.NewSecretStr(os.Getenv("ARK_API_KEY")),
    Model:        os.Getenv("ARK_MODEL"), // Your enabled model ID.
})
```

The default API prefix is `https://ark.cn-beijing.volces.com/api/v3`; the adapter
appends `/chat/completions`. A custom `BaseURL` must include its version/path
prefix, with an optional trailing slash. Do not pass a full chat URL. Bearer
API-key authentication is used; `SecretAPIKey` takes precedence over `APIKey`.
`HTTPClient` and `ClientOptions` follow the shared configuration rules.
The default targets the standard Ark data plane; Coding Plan uses different
endpoints and must be configured according to its own service documentation.

Both `Chat` and `ChatStream` support text and tool calls. Options map as follows:

| Call option | Ark request |
|---|---|
| Thinking unset | Omit `thinking`; use the provider default |
| `WithThinking(true, 0)` | `thinking.type = "enabled"` |
| `WithThinkingDisabled()` or `WithThinking(false, 0)` | `thinking.type = "disabled"` |
| `WithReasoningEffort("low")` | Top-level `reasoning_effort` |
| `WithMaxTokens(n)` | `max_tokens` |
| Temperature, top-p, tools, tool choice | Corresponding OpenAI-compatible fields |

Positive thinking budgets are rejected before dispatch; use zero for the toggle.
This differs from Anthropic's budget-based thinking. The effort values exposed by
the [Python Ark adapter](https://github.com/agentscope-ai/agentscope/blob/9c006f3865c53a3769a4c9411b3b7b4b579195e6/src/agentscope/model/_volcengine/_model.py)
are `minimal`, `low`, `medium` and `high`. Values are forwarded without rewriting;
model-specific restrictions on effort, thinking and tool choice remain provider
errors. See [Ark thinking controls](https://docs.volcengine.com/docs/ark/deep-thinking?lang=zh)
and [endpoint/authentication](https://docs.volcengine.com/docs/ark/base-url-and-authentication?lang=zh).
Other shared options (including seed, voice, response format and additional
`WithRetries` attempts) are not mapped by this adapter. Buffered calls still use
the shared HTTP helper's retry policy; streaming has no setup retry loop.

Responses retain text, reasoning, tool calls, stop reasons, usage and cache-read
tokens. `CountTokens` remains an estimate. Streams emit deltas and an assembled
`IsLast` response; inspect each chunk's `Error`, and check `ctx.Err()` after channel
closure. Do not append final assembled text to the deltas again. Supply a context
deadline and cancel when abandoning a stream; see [streaming](streaming.md).

This slice does not add `provider: volcengine` to the credential/app factory,
Responses API, media support, AK/SK signing or model/pricing cards. Construct the
adapter directly. The [runnable example](../examples/volcengine/) requires a real
API key and model ID. Adapter tests use local HTTP/SSE fixtures; they do not
establish live Ark compatibility.

### MiniMax

Direct Go construction for MiniMax's Anthropic-compatible Messages API:

```go
cm, err := model.NewMiniMaxChatModel(&model.MiniMaxConfig{
    SecretAPIKey:    model.NewSecretStr(os.Getenv("MINIMAX_API_KEY")),
    Model:          os.Getenv("MINIMAX_MODEL"),
    MaxOutputTokens: 4096,
})
```

The default prefix is `https://api.minimax.io/anthropic`; the adapter appends
`/v1/messages`. A custom `BaseURL` is the complete prefix with an optional
trailing slash, not the full Messages URL. `SecretAPIKey` takes precedence over
`APIKey`. Requests use Bearer authentication; required authentication/content-type
headers take precedence over default headers regardless of casing. Custom
`HTTPClient`/`ClientOptions` follow the shared configuration rules.

| Option | MiniMax request |
|---|---|
| Thinking unset | Omit `thinking`; retain model default |
| `WithThinking(true, 0)` | `thinking.type = "adaptive"`, without a token budget |
| `WithThinkingDisabled()` / `WithThinking(false, 0)` | `thinking.type = "disabled"` |
| `WithReasoningEffort(value)` | `output_config.effort` |
| `WithMaxTokens(n)` | Override configured `max_tokens` for this call |
| Tools / tool choice | Anthropic-format tools and tool selection |

`MaxOutputTokens` defaults to 4096; a negative configuration value or nonpositive
per-call limit is rejected. Thinking consumes the output limit too: generation
can end with reasoning but no text. Positive thinking budgets are rejected before
dispatch; use zero for the toggle. `max_tokens` stop reasons normalize to
`model.StopReasonLength` in both call paths.

According to the [official compatibility guide](https://platform.minimax.io/docs/api-reference/text-anthropic-api),
M3 defaults to thinking off and allows disabling, while M3.1-Flash thinks by
default and rejects disabling. Flash effort values include `low`, `medium`,
`high`, `xhigh` and `max`. The adapter forwards effort without rewriting it;
model-specific rejection remains observable. Structured-output fallback may try
disabled thinking, receive a rejection, then proceed to its next strategy; it
does not establish that a model can stop thinking.

The official overview describes tool choice as supported, while the detailed
[Messages reference](https://platform.minimax.io/docs/api-reference/text-chat-anthropic)
lists only `auto`. This adapter converts `auto`, `required` and named choices
to Anthropic shapes, preserving service rejections. Local wire tests establish
serialization, not acceptance by a live model. Use `auto` for the example.
Unsupported sampling controls, seed, voice, response format and additional
`WithRetries` attempts are not mapped. Buffered requests retain the shared HTTP
helper's retry policy; streaming has no setup retry loop. Anthropic prompt-cache
control markers are not added.

Preserve the full assistant reply (thinking, optional signature, text and tool
calls) before adding tool results. MiniMax also expands merged AgentScope
assistant histories into assistant/user-result messages for the provider,
preserving block order without changing the stored history.
The [runnable example](../examples/minimax/)
demonstrates this with local tool data and real model calls. Streams emit deltas
followed by an assembled `IsLast` response; inspect `Error` on every chunk and
`ctx.Err()` after closure. Do not append final assembled text to deltas again.
Use a context deadline and cancel if abandoning the stream.

Provider usage is distinct from estimated `CountTokens`. MiniMax's
[cache guide](https://platform.minimax.io/docs/api-reference/text-prompt-caching)
defines `input_tokens` as new input, with cached input reported separately.
The adapter retains those raw counts and reports effective total input as new
input plus cache-read/cache-creation tokens. Reported zero/cache-only usage and
optional trailing stream usage updates are retained.

The adaptive-thinking mapping follows [Python MiniMaxChatModel](https://github.com/agentscope-ai/agentscope/blob/f37adb1d467b7801cde830ddf2ac5cf5c5fd03bd/src/agentscope/model/_minimax/_model.py).
Effort support follows current provider docs and goes beyond that wrapper,
which suppresses output configuration. This slice covers direct text/tool
construction: app credential registration, media, other MiniMax APIs and model
cards/pricing catalogs are deferred. Tests use local fixtures; live MiniMax
compatibility has not been validated.

## Tool-call history in Anthropic Messages

Since v2.0.12, the Anthropic formatter expands merged assistant history
into ordered assistant and user messages. Consecutive tool results share a user
message, keeping all calls from the round before their results; subsequent
assistant content starts another segment. Stored messages are not mutated.
`AnthropicFormatter.Format` and `FormatMultiAgent` may therefore return more
messages than they receive. Multi-agent sender labels are added only to the
sender's own content, never before tool results.

This fixes the continuation after `UnifiedAgent` executes tools; callers of the
formatter must still provide matching IDs and a valid call/result sequence.
Thinking preservation and other provider options are separate work in #125.
The boundary handling follows the
[Python Anthropic formatter](https://github.com/agentscope-ai/agentscope/blob/d74b833943d84ba8e6b8440b0fd4d46bcdc59569/src/agentscope/formatter/_anthropic_formatter.py).
Go retains its existing typed-block conversion and renders before splitting so
filtered empty or unsupported blocks do not split consecutive tool results.
Validation uses local HTTP fixtures, not a live Anthropic request.

## Tool-call history in OpenAI-compatible chat

**v2.0.12 fix for [#7](https://github.com/agentscope-ai/agentscope-go/issues/7):**
the formatter now expands a merged agent reply into an assistant message with
`tool_calls`, one `role: "tool"` message per result, and any subsequent assistant
messages. Versions v2.0.10 and v2.0.11 could keep only the last tool result from
such a reply, causing OpenAI or DeepSeek to reject the next request with a missing
preceding `tool_calls` error.

This follows the result-boundary splitting used by the
[Python OpenAI formatter](https://github.com/agentscope-ai/agentscope/blob/5ff52f877de12d66a30d55af279dd4f42b1590f3/src/agentscope/formatter/_openai_formatter.py#L343).
The Go fix retains the existing provider-specific text, thinking and media
conversion. Agent state and checkpoint formats are unchanged. Direct users of
`OpenAIFormatter.Format` or `FormatMultiAgent` should allow multiple output
messages per input message. Custom histories must still supply matching tool-call
IDs and results in the correct order.

## Text-to-Speech (TTS)

agentscope-go includes TTS models for audio synthesis, usable standalone or via `TTSMiddleware`.

### DashScope TTS

`DashScopeRealtimeTTS.SynthesizeStream` delivers exactly one terminal response
and closes its channel. Check `Response.Err` before consuming `Content`:
HTTP, transport, body-read and cancellation failures arrive in that response
with `IsLast: true`. The error preserves wrapped causes for `errors.Is`.
This adapter buffers the HTTP response; it does not emit incremental audio.
`TTSMiddleware` treats audio as best-effort: it skips error responses, closes
any audio block already started, and does not retry a failed stream.
This does not change other providers' streaming error behavior.

Standard and realtime (CosyVoice) TTS:

```go
ttsModel, _ := tts.NewDashScopeTTSModel(tts.DashScopeConfig{
    APIKey: os.Getenv("DASHSCOPE_API_KEY"),
    Model:  "cosyvoice-v3-flash",
    Voice:  "longxiaochun",
})
audio, _ := ttsModel.Synthesize(ctx, "Hello world")
```

Models: `cosyvoice-v1`, `cosyvoice-v2`, `cosyvoice-v3-flash`, `cosyvoice-v3-plus`, `qwen3-tts-flash`, `qwen3-tts-flash-realtime`

### OpenAI TTS

```go
ttsModel, _ := tts.NewOpenAITTSModel(&tts.OpenAITTSConfig{
    APIKey: os.Getenv("OPENAI_API_KEY"),
    Model:  "tts-1-hd",
    Voice:  "alloy",
})
```

Models: `tts-1`, `tts-1-hd`

### Gemini TTS

Uses the Gemini generateContent API with audio response modality:

```go
ttsModel, _ := tts.NewGeminiTTSModel(tts.GeminiTTSConfig{
    APIKey: os.Getenv("GEMINI_API_KEY"),
    Model:  "gemini-3.8-flash-tts",
    Voice:  "Kore",
})
audio, _ := ttsModel.Synthesize(ctx, "Hello from Gemini TTS")
```

Models: `gemini-3.8-flash-tts`

`GeminiTTSConfig.SpeakingRate` is ignored: the Gemini `voice_config` does not
accept a `speaking_rate` field, so setting it has no effect.

## Common Call Options

All providers accept the common `CallOption` type; supported options and mappings
vary by adapter. Consult the provider sections above:

```go
resp, _ := cm.Chat(ctx, msgs,
    model.WithTemperature(0.7),
    model.WithMaxTokens(1024),
    model.WithTopP(0.9),
    model.WithTools(toolSchemas),
    model.WithToolChoice(&model.ToolChoice{Mode: "auto"}),
    model.WithThinking(true, 5000),
    model.WithReasoningEffort("high"),
    model.WithVoice("alloy"),
    model.WithRetries(3, time.Second),
    model.WithSeed(42), // sent by OpenAI, DashScope, DeepSeek, Moonshot, Ollama and xAI
)
```

Thinking budgets are provider-specific. DeepSeek and Moonshot use only the
enable/disable flag; see [thinking options](#deepseek-thinking-v2012) for
the request mapping and [Moonshot](#moonshot-kimi) for Kimi K3 exceptions.

For `OpenAIChatModel.Chat` and `AnthropicChatModel.Chat`, `model.WithRetries`
configures additional attempts and the delay between them. Their retry waits
honor the caller's context: cancellation and deadlines return errors matching
`context.Canceled` and `context.DeadlineExceeded`, respectively.

### OpenAI-compatible request mapping

The OpenAI Chat Completions, DashScope, DeepSeek, Moonshot, OpenAI-compatible
Ollama, xAI and Volcengine adapters build their request body with the same
helper for `Chat` and `ChatStream`. The two paths differ only in
`stream: true` and `stream_options.include_usage`; every other call option maps
identically, so an option cannot be supported on one path and silently ignored
on the other.

| Adapter | `WithMaxTokens` | `WithThinking` | `WithVoice` | `WithSeed` | `temperature` / `top_p` |
|---|---|---|---|---|---|
| OpenAI | `max_completion_tokens` | not sent | audio + modalities | sent | sent |
| DashScope | `max_tokens` | `enable_thinking` | audio + modalities | sent | sent |
| DeepSeek | `max_tokens` | `thinking.type` enabled/disabled | not sent | sent | sent |
| Moonshot (non-K3) | `max_tokens` | `thinking.type` enabled/disabled | not sent | sent | sent |
| Moonshot K3 | `max_completion_tokens` | not sent (always thinks) | not sent | sent | not sent |
| Ollama | `max_tokens` | disabled -> `reasoning_effort: "none"`; enabled -> nothing | not sent | sent | sent |
| xAI | `max_tokens` | not sent | not sent | sent | sent |
| Volcengine | `max_tokens` | `thinking.type` enabled/disabled | not sent | not sent | sent |

`WithTools` and `WithToolChoice` are sent by all seven adapters.
`WithReasoningEffort` is sent by Volcengine; Ollama uses `reasoning_effort:
"none"` only to disable thinking, and the other adapters ignore it.
`WithResponseFormat`, `WithThinkingBudget` and `WithThinkingLevel` have no
request-body mapping in this family (Volcengine rejects a positive thinking
budget before dispatch). Provider-specific defaults and validation stay in the
provider sections above.

## Fallback Model

Automatic failover from a primary to a backup provider:

```go
cm := model.NewFallbackChatModel(primaryModel, fallbackModel)
```

With a cloud primary and a local fallback, the cloud later receives the tool
calls the local model wrote. Set `cm.CanonicalReplay = true` (experimental) to
send each model the arguments of calls written by models later in the chain
as compact JSON with sorted keys; see
[replaying the local model's tool calls](edge-deployment.md#replaying-the-local-models-tool-calls-experimental).

## Structured Output

Force any model to produce JSON matching a schema:

```go
result, _ := model.GenerateStructuredOutput(ctx, cm, msgs, jsonSchema)
```

Use `model.GenerateStructuredOutputWithUsage` when the call's tokens must land in
a budget or a cost ledger. It returns `(json.RawMessage, *ChatUsage, error)` and
accumulates usage across strategy attempts such as retries and fallbacks, instead
of reporting only the last one. Agent-driven compression uses it, and the reply
loop re-emits the total as a `model_call_end` event so budgets and cost tracking
include compression spend.

## Model Cards

Query bundled model metadata:

```go
card, _ := model.GetModelCard("claude-sonnet-4-6")
// card.Name, card.Provider, card.ContextSize, card.OutputSize

models := model.ListModels()          // all 116 model cards
models = model.ListModels("openai")   // filter by provider
```

116 model cards + 9 TTS model cards are bundled and accessible at runtime via `//go:embed`.

## Model Card Summary

| Provider | Chat Models | Embedding Models | TTS Models |
|----------|------------|------------------|------------|
| OpenAI | 17 | 2 | 2 |
| Anthropic | 14 | — | — |
| DashScope | 19 (incl. GLM-5.2) | 2 | 6 |
| DeepSeek | 5 | — | — |
| Gemini | 13 | 2 | 1 |
| Moonshot | 10 (incl. Kimi K3) | — | — |
| Ollama | 9 | — | — |
| xAI | 11 | — | — |
| Zhipu | 4 | — | — |
| Volcengine | 5 | — | — |
| MiniMax | 3 | — | — |
| **Total** | **110** | **6** | **9** |

110 chat + 6 embedding = the 116 bundled cards under `pkg/agentscope/model/models/`.
The 9 TTS cards are a separate embed under `pkg/agentscope/tts/models/`. Verify
with `find pkg/agentscope/model/models -name '*.yaml' | wc -l`.

## Content policy signals (v2.0.13)

`OpenAIConfig`, `AnthropicConfig`, and `GeminiConfig` accept
`RaiseOnContentPolicy`. It defaults to false. When enabled, an explicit output
filter finish reason is exposed as `*model.ContentPolicyError` in
`ChatResponse.Error` for both buffered and streamed responses. Check the error
on every stream chunk. The response and usage remain available, and `Chat` does
not turn a successful HTTP response into a returned Go error. Anthropic
`refusal` remains a distinct stop reason.

The error records the provider, original finish reason, and whether an earlier
stream chunk was delivered. It does not infer a review requirement.

For Volcengine Ark, set `VolcengineConfig.RaiseOnContentPolicy` (default false)
to classify **input** blocks. On HTTP 400, the adapter matches the following
`error.code` values case-insensitively:

- `InputTextSensitiveContentDetected` and `InputTextSensitiveContentDetected.PolicyViolation`
- `InputImageSensitiveContentDetected` and `InputImageSensitiveContentDetected.PolicyViolation`

Because the request failed before a response or stream was available, check
the Go error returned by `Chat` or `ChatStream`, not `ChatResponse.Error`.
Use `errors.As` to obtain a `*model.ContentPolicyError` with phase
`model.PolicyPhaseInput`, the original code and the top-level `request_id`
when present. The underlying HTTP error remains in the error chain.
Unlike the [Python Ark adapter](https://github.com/agentscope-ai/agentscope/blob/64e1ac65338a71e6f115461d03938d3eca522dbf/src/agentscope/model/_volcengine/_model.py#L180-L210),
Go leaves generic `SensitiveContentDetected` codes unclassified because they
do not identify the phase. Output codes and message text do not trigger this mapping.

The buffered agent checks this error before saving assistant content. An output
block with no partial output or review requirement may retry within the existing
`ModelConfig.MaxRetries` attempt budget. Input and unknown-phase blocks skip
same-model retries and may use the configured fallback. Partial-output and
review-required blocks stop both retries and fallback. `FallbackChatModel`
applies the same restrictions within its existing primary retry budget.

A policy block from an established stream is terminal, including one that has
not published content yet. It is never replayed or sent to a fallback model.
Compression, fork summaries and structured generation preserve policy errors;
compression leaves history intact when its summary is blocked. The OpenAI
server maps them to HTTP 400 with code `content_filter`.

Python AgentScope's [OpenAI adapter](https://github.com/agentscope-ai/agentscope/blob/main/src/agentscope/model/_openai_chat/_model.py)
raises its opt-in content-block exception directly. For output blocks, Go retains the response and
puts the typed error on it to preserve the existing `Chat` response contract.

Input-side policy detection is also opt-in through `RaiseOnContentPolicy` on
`DeepSeekConfig`, `MoonshotConfig`, `MiniMaxConfig`, `DashScopeConfig`, and
`OpenAIResponseConfig`. HTTP detection requires status 400 and an explicit
provider code; Gemini uses `promptFeedback.blockReason`. Original HTTP errors
remain available through `errors.As`. Responses safety codes use the unknown
phase because they do not identify which side was blocked; explicit review
codes prevent failover, following the [Python Responses adapter](https://github.com/agentscope-ai/agentscope/blob/main/src/agentscope/model/_openai_response/_model.py).
