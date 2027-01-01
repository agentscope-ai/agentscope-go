# Agent streaming

`UnifiedAgent.ReplyStream` streams provider text and thinking deltas by default
when no middleware is installed. Ordinary reasoning rounds and the forced final
summary use `model.ChatModel.ChatStream`; the final assembled response supplies
history and usage once. `Reply` drains the same path synchronously and returns
terminal reply errors instead of treating earlier tool-round content as success.

Use `UnifiedAgent.ReplyStreamMessage(ctx, msg)` to start a reply with one native
user message. Pass a `message.UserMsg` with `message.TextBlock` and
`message.DataBlock` values or pointers. A data block accepts a
`message.Base64Source` or `message.URLSource` value or pointer. Data-only
messages are supported. The selected model and formatter determine which
media types can be sent.

The agent copies the top-level metadata map. Its values are shared, so treat
nested maps, slices, and pointers as immutable or supply private copies. The
agent can retain these values in its history and checkpoints.

With `agent.WithThreadInput`, the same message
and thread cursor are captured together by [reply recovery](reply-recovery.md)
before the first model call. `OnReply` receives the message's text in
`UserInput`. It can reject a typed reply, and changing that text ends the reply
with an error.

For a typical successful round, content events arrive between model-call start
and end:

```text
reply_start
model_call_start
thinking_block_start
thinking_block_delta ...
text_block_start
text_block_delta ...
thinking_block_end
text_block_end
model_call_end
reply_end
```

Providers determine which blocks arrive and their ordering. Blocks have stable
presentation IDs within a model operation. Anonymous text/thinking deltas are
coalesced by kind; explicitly identified blocks stay separate. History retains
the provider's final content and metadata, so presentation block IDs and grouping
need not match history. Data blocks are published from the final response. Tool
execution waits for a successful final response and the existing validation and
permission checks; partial tool arguments are never executed speculatively.

The final assembled text/thinking must agree with the published prefix. Only
unpublished suffixes or new blocks are emitted from it. A rewritten final response
is an error, not permission to silently replace already displayed content.

## Buffered compatibility

Use `agent.WithModelStreaming(false)` when constructing an agent to keep buffered
model calls. Installing any legacy middleware also keeps the buffered path:
`OnModelCall` can block, redact or replace a complete response, and raw deltas
must not escape before that check. This includes middleware that only observes
events; there is no automatic inference that a custom chain is safe to stream.

A model that returns `model.ErrStreamNotSupported` before streaming starts falls
back to its `Chat` method. Other setup errors retain bounded configured retries
and fallback. A proxy that accepts only non-streaming requests should use the
buffered option; arbitrary HTTP or parsing errors do not imply lack of streaming
support. Custom models must implement `ChatStream` or explicitly return the
unsupported sentinel; embedding a nil model interface is not an implementation.

On the buffered path, a response that carries `ChatResponse.Error` (for example
an OpenAI Responses answer cut at `max_output_tokens`) is kept in history and
the reply continues, emitting a `model_partial_response` custom event.
`TeamPipeline` reports a member whose final model round carried that event as
an error result, and the goal pipeline's agent adapters fail the step.

The loop bridge, compression and structured-output helper calls retain their
existing buffered paths. A stream-aware middleware API is separate future work.

## One-time text continuation

For ordinary reasoning steps using a `*model.OpenAIChatModel`, opt in with
`agent.WithLengthContinuation(firstTokens, totalTokens)`:

```go
// chat is a *model.OpenAIChatModel.
a := agent.NewUnifiedAgent("writer", "Write a short report.", chat,
    agent.WithLengthContinuation(1024, 1536))
```

The first request sets `max_completion_tokens` to the smaller limit. If it
returns only text, stops for `length` and reports 900 output tokens, the
second request can use at most 636. Either nonpositive limit disables the
option. Missing, zero or over-limit usage on a truncated response prevents
continuation. A second `length` stop, a spent budget or a failed continuation
ends the reply with an error. The provider must honor the limits and report
usage; the agent cannot retract deltas already displayed.

The second request includes the partial answer as an assistant message and
sends no tools. On verified local or private OpenAI-compatible endpoints
(excluding Ollama), or when `OpenAIConfig.AllowOpenTurnContinuation` is set,
the SDK ends the continuation request with that trailing assistant message and
sets `continue_final_message: true` and `add_generation_prompt: false` on that
request only so the model continues the open turn directly without a synthetic
user prompt. If the server rejects prefill with HTTP 400 or 422 (other than a
context-window overflow error), the SDK disables open-turn prefill on that
model instance for the rest of the session and retries once with a synthetic
user continuation prompt, which is also the default for official OpenAI,
hosted APIs, public URLs, and Ollama. The SDK appends new text to the same
block and stores one assistant reply, without any temporary prompt. It does
not guess whether the model itself repeated words. Both requests share one
iteration and one model operation: `ModelCallEnd` reports combined usage,
while `turn_stats` counts two calls. There is no compression, retry or
fallback between the two.

Structured output, forced final summaries and buffered paths keep their
existing behavior. Tool calls, thinking and refusals are not continuable.
This is a narrower version of [Python's bounded continuation](https://github.com/agentscope-ai/agentscope/pull/4527).

## Failure and cancellation

Once a stream is established, the agent does not retry or switch models after
failure. A terminal error, channel closure without a final response, inconsistent
final content, uncontinued length stop or content-filtered completion ends the
model operation with an error. The failing generation is not committed to Agent
history; earlier successful tool rounds remain. Already displayed text cannot be
retracted and must be treated as incomplete when `ReplyEndEvent` reports failure.

OpenAI-compatible providers must send `[DONE]` or a nonempty `finish_reason`;
clean EOF without either and malformed JSON chunks are reported as failures.
OpenAI Responses streams end at `response.completed`, `response.incomplete` or
`response.failed`; a status other than `completed` is reported as the stream's
error.
Gemini final responses retain tool calls and require a completion reason;
Anthropic stop reasons are propagated. Custom providers remain responsible for
honest terminal `IsLast` and `Error` values.

Consume until channel closure and inspect terminal events. If stopping early,
cancel the context passed to `ReplyStream` so sends and the upstream request can
stop. The agent cancels the per-attempt context on completion or error as well.
Cancellation can close the public channel before closing events are delivered;
inspect `ctx.Err()`. This cannot force a custom provider that ignores its context
to terminate or prove that a remote service has stopped computing.

Try [the streaming example](../examples/streaming/). Actual token latency also
depends on the model, proxy buffering and network. Local protocol fixtures verify
incremental delivery; they are not live-service latency benchmarks.
