# Tools

## Overview

Tools give agents the ability to execute actions. The `Tool` interface embeds `permission.Checker` for fine-grained access control.

## Built-in Tools

The tools below are available from `pkg/agentscope/tool`. Registration is
explicit; the enhanced toolkit includes only the coding tools listed below.
Workspace and device packages provide additional tools.

| Tool | Description | Safety |
|------|-------------|--------|
| `AskUser` | Collect structured choices through an external host | Opt-in; validates questions and answers; permission rules still apply |
| `Bash` | Execute shell commands | AST-level injection detection, dangerous path protection, read-only command recognition, interpreter-attack detection |
| `execute_shell_command` | Bare shell execution (`command` + optional `timeout`) | **None of `Bash`'s analysis.** No AST injection check, no interpreter-attack check, no read-only classification; `CheckPermissions` is the `BaseTool` passthrough. Register `Bash` unless you specifically need this shape |
| `Read` | Read files with line numbers, `offset`/`limit` (default 2000 lines, 1 MB file cap). Images come back as base64 `DataBlock`s | Path validation, per-line truncation at 2000 chars, `MaxInlineImageBytes` (256 KB) image cap |
| `view_text_file` | Bare text read (`path` or `file_path`), whole file as JSON | 1 MB cap and directory check, but it resolves with `filepath.Clean`/`Abs` only: it does **not** go through `resolvePath`, so it is **not** workspace-jailed and returns no images. Use `Read` when a jail is configured |
| `Write` | Create/overwrite files | 10 MB input cap, atomic replacement, unified diff in response metadata |
| `Edit` | Search/replace in files | Unified diff in response metadata |
| `MultiEdit` | Apply several edits to one file | Unified diff in response metadata |
| `ApplyPatch` | Apply a unified/patch-style diff | Unified diff in response metadata |
| `Glob` | File pattern matching | Read-only |
| `Grep` | Text search with regex | Read-only |
| `LSP` | Language-server queries | Read-only |
| `NotebookEdit` | Edit Jupyter notebook cells | Mutates the notebook file |
| `WebFetch` | Fetch a URL | SSRF guard |
| `Agent` | Spawn a sub-agent | Creates agents; not read-only |
| `ResetTools` | Activate/deactivate tool groups | Mutates the toolkit: changes which tools the agent can call. Not flagged `ReadOnly` |
| `compress_context` | Summarize older context on the model's own initiative | Rewrites the agent's message history; not concurrency-safe |
| `ScheduleCreate` / `ScheduleDelete` / `ScheduleList` / `ScheduleView` | Manage scheduled tasks | Need a `schedule.Scheduler` in the context |
| `task_create` | Create tasks with dependencies | Mutates the task store; bidirectional blocks/blockedBy |
| `task_get` | Get task details | Read-only |
| `task_list` | List all tasks | Read-only |
| `task_update` | Update task status/fields | Mutates the task store; dependency tracking |

`tool.NewEnhancedToolkit()` returns the coding-agent core: `Bash`, `Read`,
`Write`, `Edit`, `MultiEdit`, `ApplyPatch`, `Glob` and `Grep`. Everything else is
opt-in:

```go
// The coding-agent core (8 tools):
tk := tool.NewEnhancedToolkit()

// Or pick individually:
// tk := tool.NewToolkit(tool.BashTool(), tool.ReadTool(), tool.WriteTool())

tk.AddGroup("web", tool.WebFetchTool()) // grouped: activate/deactivate together
tk.ActivateGroup("web")
```

### Bash Tool Options

```go
tool.BashTool(
    tool.WithCwd("/path/to/workdir"),  // set working directory
)
```

### Workspace backend support

With `ctx = tool.WithBackend(ctx, workspace.NewToolBackend(ws))`, Bash commands
and file searches use the same workspace as Write. Use workspace-relative paths
with forward slashes for Glob and Grep.

- **Bash** returns one final chunk when the caller requests a stream. Without
  an explicit backend, local Bash still streams line by line. Background jobs
  retain the backend and sandbox policy, so keep the workspace open until they finish.
- **Glob** matches filenames in one directory. `src/*.go` works. Recursive
  patterns (`src/**/*.go`) and wildcard directories (`*/main.go`) return an error.
- **Grep** can search a directory tree or a single file. To limit a search to
  Go files under `src`, set `path` to `src` and `include` to `*.go`. The `type`
  option and directory patterns in `include` or `glob` return an error. Grep
  reads each candidate file through the backend, so a remote search can cost
  one network read per file.

## PowerShell output on Windows

On Windows, `Bash` and persistent `Shell` sessions decode recognized complete
PowerShell CLIXML output into text. Progress records in those recognized
envelopes are omitted, as in the Python AgentScope decoder. Incomplete,
malformed, unrecognized, or over-budget envelopes are returned in their
captured form; normal output around an envelope is retained. Information
objects with additional metadata also remain intact. If an incomplete envelope
is rejected before its boundary can be established, the rest of that command
is passed through without further decoding. A streamed envelope can be delayed
until it closes or the pending buffer is flushed.

The local shell combines stdout and stderr before decoding. A program that
intentionally prints an identical valid CLIXML envelope, or whose output is
interleaved inside one, cannot be distinguished reliably after that merge.
Scanner-based Bash output retains its existing line-ending normalization.

## AskUser

`tool.AskUserTool()` lets a model ask structured questions through your
application's frontend. It is an external tool: the host presents the questions,
collects the user's choices or free text, and submits the result to the agent.
Register it only in an application that supports this interaction.

```go
assistant := agent.NewUnifiedAgent("assistant", "Help the user.", cm,
    agent.WithToolkit(tool.NewToolkit(tool.AskUserTool())),
    agent.WithPermissionContext(permission.NewContext(permission.ModeDefault)),
)
```

Here `cm` is your `model.ChatModel`. The permission context is required: it also
initializes the channels used for confirmation and external-result submission.
Consume `assistant.ReplyStream` and handle both `RequireUserConfirmEvent` and
`RequireExternalExecutionEvent`; plain `Reply`, the loop runner and the stock
console do not provide an AskUser UI. The complete
[offline example](../examples/ask_user/main.go) shows the event flow with a scripted
model and a simulated answer. It does not demonstrate real user authorization.

### Questions and answers

Input uses `AskUserParams`, containing one to four `AskUserQuestion` values.
Each question has unique question text, a nonblank header of at most 12 Unicode
code points, and two to four `AskUserOption` values. Option labels are unique
within a question; labels and descriptions must be nonblank. `Context` carries
supporting material. `MultiSelect` enables multiple choices; `Preview` is allowed
only for single-select questions. The host should always offer free-text input,
without adding a synthetic "Other" option.

For each external call, use its ID and name in the submitted `ToolResultBlock`.
A successful result has readable `Output` plus structured `Metadata`. For example,
the metadata for the question "Which client language?" with an option labeled
"Go" is:

```json
{
  "answers": [
    {"question": "Which client language?", "selected": ["Go"]}
  ]
}
```

The exported `AskUserMetadata` and `AskUserAnswer` types match this JSON shape.
`Metadata` itself is a `map[string]any`; `map[string]any{"answers": answers}`
accepts a typed `[]tool.AskUserAnswer`. Include exactly one answer for every
question, using its exact text. Selected labels must belong to that question
and must not repeat. A single-select answer accepts at most one label. Every
answer needs a selection or nonblank `other` free text; free text may accompany
a selection. Answer order need not match question order.

### Validation, permissions and recovery

Invalid input becomes an error tool result before external handoff. Successful
answers are checked against the original questions; invalid success metadata
becomes an error result without retaining that metadata. Error, denied and
interrupted results do not require answers. `SubmitExternalResult` returns no
error: observe `ToolResultEndEvent` for the outcome. Submission transfers ownership
of the result and its nested values; do not mutate them afterward.

Set the submitted event's `ReplyID` to the request event's `ReplyID`, for
`SubmitExternalResult` and `SubmitUserConfirm` alike. Providers may repeat
tool-call IDs across replies, so a waiting reply drops an answer that names
another reply, such as a late answer to a canceled reply, and keeps waiting
for its own. An empty `ReplyID` matches by tool-call ID only.

AskUser allows the question interaction at the tool level in normal permission
modes. Explicit deny/ask rules still apply; `ModeDontAsk` denies the tool. Asking
or answering a question does not authorize another tool action. The host remains
responsible for collecting a real response and applying its own access controls.

`ResumeReplyStream` (with `WithReplyRecovery`) continues an active checkpoint
under its reply ID: a call that awaited approval goes through the current
permission check again, asking where it asks, and a submitted call is
requested again, so an answer to the request the host saw before the restart
still reaches them. It checks that a submitted call still names an active
external tool and honors current permissions and validation before requesting
execution. Missing, inactive or no-longer-external tools produce error results.

A reply with new input (`Reply` or `ReplyStream`, also after a plain restore
with `WithState`) instead closes the agent's calls that an earlier reply left
without a result, with no result in any message and not marked finished:
nothing runs and nothing is asked again. Each such call gets a result with
state `interrupted` in its call's message, before the new input. The result
tells the model that a call awaiting approval did not run and was not refused;
that a submitted external call may have run on the host, or may still be
running, and that a result the host returns now is not recorded; and that a
call cut off mid-step may or may not have taken effect. When it closes any
call, the answers still queued for earlier requests are dropped, so they
cannot answer a later call that reuses an ID. A result or confirmation the
host submits later for a closed call is dropped when it names the earlier
reply's ID; with an empty `ReplyID` it matches by call ID, so it can answer a
later call that reuses the ID, as any late answer can. The texts describe the
calls as the restored state records them. A reply blocked in process on an
approval saves nothing while it waits, so a call is restored as awaiting
approval only from a state saved during that wait, by the host or by an
overlapping reply. If the user approved it and the tool started before the
process stopped, the call's result tells the model it did not run. A save after
delivering the answer narrows that window, but cannot be ordered before the
tool starts: the answer is queued before the waiting reply reads it, and no
event marks the call as approved. A host that keeps its
own transcript from events applies the `ToolCallsInterruptedEvent` itself:
`Msg.AppendEvent` ignores custom events. Before its first model call the reply emits one
`agent.ToolCallsInterruptedEvent` custom event listing the closed calls, and
no tool events for them: they belong to the earlier reply, whose messages hold
their results. While another reply core of the agent is still running (a
canceled reply whose tool ignores cancellation), nothing is closed or dropped:
that core may record results after the new input, a submitted call it waits
for is requested again, and a call it awaits approval for ends the new reply
with a waiting message. Wait for the earlier core before starting a reply.
Without reply recovery, the closing is saved with the agent's next checkpoint.
To have such calls answered, resume the reply with `ResumeReplyStream` before
sending new input. Validated metadata survives recorded results, terminal events and `Msg.AppendEvent`.
Multi-block external output is retained in state, with supported text/data events
emitted in order subject to the existing event data-size cap. Reading all text
from a block list requires inspecting `Output`; `GetOutputText()` returns only
the first text block.

Custom tools can implement the optional `tool.InputValidator` for semantic input
checks after schema validation, and `tool.ExternalResultValidator` to validate
successful external results. The required `Tool` interface is unchanged. See the
[upstream design](design/upstream-sync-v2.0.11.md) for Python references and the
intentional differences in permission and invalid-result handling.

## Custom Function Tools

Wrap any Go function as a tool:

```go
weatherTool := tool.NewFunctionTool(
    "get_weather",
    "Get current weather for a city",
    json.RawMessage(`{
        "type": "object",
        "properties": {
            "city": {"type": "string", "description": "City name"}
        },
        "required": ["city"]
    }`),
    func(ctx context.Context, input map[string]any) (any, error) {
        city, _ := input["city"].(string)
        return map[string]any{"city": city, "temp": "22°C"}, nil
    },
)
```

## Bounded tool dispatch (experimental)

Add `agent.WithToolConcurrencyLimit(n)` to a configured UnifiedAgent to limit
concurrent tool execution within each reply:

```go
assistant := agent.NewUnifiedAgent(
    "assistant", "Compare independent records.", chatModel,
    agent.WithToolkit(toolkit),
    agent.WithToolConcurrencyLimit(3),
)
```

The width must be positive; applying zero or a negative width panics during
construction. Omitting the option preserves the existing dispatch behavior.
This additive option is experimental, including in the Stable-tier `agent` package.

Only consecutive concurrency-safe calls can share the worker pool. Unsafe tools,
human confirmation and external-tool execution retain their sequential barriers.
MCP-adapted tools are concurrency-safe by default, so the same option can limit
local calls to capacity-limited MCP servers. A slot covers the complete framework
permission/acting operation until actual return. Each idle worker takes the next
queued call; it does not wait for the entire batch to finish before refilling.
Queue selection and recorded results/events follow call order, while actual
invocation and completion order between workers are unspecified. Width one keeps
the concurrent batch's joined publication timing; it does not change a tool's
concurrency-safety classification. Execution hooks remain serialized and only
describe admitted calls. Ordinary tool errors do not cancel siblings.

After the agent observes cancellation it stops admitting the tool step's remaining
calls, including later sequential/interactive barriers. Never-admitted calls are
recorded as `ToolResultInterrupted` and finished. Already-admitted calls retain
their actual outcomes, even when cancellation races their start. A tool that
ignores context cancellation retains its slot and recovery ownership until it
returns; closing the outward event stream does not establish cleanup. Cancellation
can suppress event delivery, so recorded context and stream closure are distinct.

Pending-call recovery also uses the configured width. Successfully saved
interrupted results are not executed again on explicit resume. Existing
[checkpoint failure/replay semantics](reply-recovery.md#limits-of-the-contract)
remain: a canceled or failed save can leave an older pending snapshot. The option
does not add a checkpoint safe point, schema change, detached persistence or an
exactly-once effect guarantee.

The limit applies to one reply's framework workers. Batch descriptors and results
still grow with the number/size of model-emitted calls; tool-owned child work,
other agents/replies and deployment-wide quotas need their own controls. A shared
`OnActing` semaphore remains useful for downstream occupancy across agents. The
loop bridge remains sequential and is unaffected by this option.

## Tool Groups

Organize tools into activatable groups:

```go
tk := tool.NewToolkit(weatherTool, searchTool, calcTool)
tk.AddGroup("research", searchTool, calcTool)
tk.ActivateGroup("research")   // only research tools available
tk.DeactivateGroup("research")  // restore defaults
```

The `ResetTools` meta-tool lets agents manage groups themselves.

## MCP Tools

Discover and use remote tools via Model Context Protocol:

```go
client, _ := mcp.NewHttpClient(ctx, &mcp.HttpConfig{URL: "http://mcp-server:8080"})
mcpToolkit, _ := mcp.NewMCPToolkit(ctx, client)
merged := mcp.MergeToolkits(mcpToolkit, localToolkit)
```

All three built-in clients and `mcp.NewMCPToolkit` sort discovered tools by tool
name so tool schemas remain deterministic across server restarts;
`mcp.MergeToolkits` preserves the order of the passed toolkits and each
toolkit's tools.

### Choosing an MCP client

| Client | Use for |
|--------|---------|
| `StdioClient` | MCP servers run as local subprocesses (e.g. `npx @modelcontextprotocol/server-filesystem`) |
| `HttpClient` | Simple 2024-11-05-era servers answering bare JSON-RPC POST |
| `streamablehttp.Client` | Spec-compliant Streamable HTTP servers (spec 2025-03-26 and later), backed by the official go-sdk |

```go
import "github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/mcp/streamablehttp"

client, err := streamablehttp.NewClient(ctx, &streamablehttp.Config{
    BaseURL: "http://localhost:8080/mcp", // required
    // Optional:
    // HTTPClient: &http.Client{Timeout: 30 * time.Second},
    // Headers:    map[string]string{"Authorization": "Bearer " + token},
    // ProtocolVersion: "2025-03-26", // pin only for testing/debugging
})
if err != nil {
    return err
}
defer client.Close() // idempotent; session ends here, not with the handshake ctx

mcpToolkit, err := mcp.NewMCPToolkit(ctx, client)
```

`Headers` are injected only when the SDK did not set the same header, so they
never override protocol headers. `ProtocolVersion` is empty by default: the
SDK negotiates automatically, and both the 2026-07-28 revision and older 2025
versions (e.g. 2025-03-26) work through the same client. The context passed to
`NewClient` governs the connect handshake only — the session lives until
`Close`, which is idempotent and concurrency safe; `CallTool` is safe for
concurrent use.

The go-sdk dependency (pinned to v1.8.0) is opt-in: only importing
`mcp/streamablehttp` compiles it, while importers of `mcp` alone do not need
it. See [the self-contained demo](../examples/mcp_streamable/), which includes
an in-process spec-compliant server.

All three MCP clients preserve embedded resource text as text blocks and
embedded blobs and audio as base64 data blocks, in server order. Text-only
tool-result formatters show a media placeholder for inline data. Resource
references are never fetched by this conversion.

Tool results that carry MCP `structuredContent` without a top-level MCP text block are
surfaced as a JSON text block in the `ToolResponse`, on all three clients;
a top-level text block suppresses this fallback. On the
Streamable HTTP client, numbers in that fallback JSON pass through the go-sdk
decode (`float64`), so integers beyond 2^53 lose precision; the stdio and
bare-HTTP clients carry the wire JSON verbatim.

MCP servers may also elicit user input in the middle of a tool call. Set
`ElicitationHandler` on `mcp.StdioConfig` (subprocess servers) or
`streamablehttp.Config` (Streamable HTTP servers) to declare the capability
and resolve `elicitation/create` requests through your own UI; the handler
receives the server's message and requested JSON Schema and answers with
accept/decline/cancel plus optional form content. Without a handler the
capability stays undeclared and elicitation requests fail fast with -32601.
The bare-POST `mcp.HttpClient` has no inbound channel and cannot elicit.

### Stdio MCP progress

To show progress before an individual tool returns, pass
`mcp.WithStdioProgress()` to `mcp.NewMCPToolkit` or `mcp.NewToolkitRefresher`.
The option applies only to a `*mcp.StdioClient` and survives tool refreshes.
This example uses a connected `stdioClient` and a chat model `m`.

```go
tk, err := mcp.NewMCPToolkit(ctx, stdioClient, mcp.WithStdioProgress())
if err != nil {
    return err
}
a := agent.NewUnifiedAgent("exporter", "Use the export tool.", m, agent.WithToolkit(tk))
events, err := a.ReplyStream(ctx, "Export the photos")
if err != nil {
    return err
}
for e := range events {
    if ev, ok := e.(event.CustomEvent); ok && ev.Name == "mcp_progress" {
        fmt.Println(ev.Value)
    }
}
```

When the server reports 3 of 10, the event's `Value` looks like this.

```json
{
  "tool_call_id": "call_42",
  "progress": 3,
  "total": 10
}
```

Match `tool_call_id` to the tool's start events. Both numbers can be
fractional. An omitted `total` means the total is unknown. Zero is preserved.
Updates follow both start events and precede `ToolResultEndEvent`. They stay
out of the saved result. A slow consumer can miss older updates, and a server
may send none. Always use the final result to determine completion.

The default, HTTP clients, direct `CallTool` calls and concurrent batches
remain final-only. Canceling a stream stops progress without terminating
the shared subprocess. Stdio still serializes requests until the server
replies. Use `Close` or `Reconnect` if the server is unresponsive.

## Document Parsers (RAG)

The `rag/parser` package converts common file formats into `rag.Document` slices ready for indexing. Each parser supports configurable text chunking with overlap.

### Supported Formats

| Parser | Extensions | Description |
|--------|-----------|-------------|
| `TextParser` | `.txt`, `.md`, `.csv`, `.log` | Plain text with configurable chunking; removes a leading UTF-8 BOM |
| `PDFParser` | `.pdf` | PDF 1.x and 2.0 text extraction and chunking per physical page |
| `WordParser` | `.docx` | Extracts Word run text, preserving tabs and line breaks |
| `ExcelParser` | `.xlsx` | Row-based text extraction from spreadsheets |
| `PPTParser` | `.pptx` | Slide text in presentation order from Strict and Transitional PowerPoint files |

`PPTParser` uses the one-based position in the presentation for `slide_number`
and the slide portion of the document ID. Blank slides count toward the
position but produce no chunks. If the slide list or its relationships cannot
be resolved, the parser falls back to numbered slide filenames. Replace old
index entries when reindexing decks whose slide order differs from those
filenames to avoid stale references.

### Usage

```go
import "github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/rag/parser"

// Parse a PDF into document chunks
p := &parser.PDFParser{Cfg: parser.DefaultChunkConfig()}
f, _ := os.Open("report.pdf")
docs, _ := p.Parse(ctx, f, "report.pdf")

for _, doc := range docs {
    fmt.Printf("Page %v: %s\n", doc.Meta["page"], doc.Content)
}
```

PDF chunks carry a one-based physical page number. Blank or image-only pages
do not emit chunks or shift subsequent page numbers. `ReActAgent.WithKnowledge`
includes the page when available in retrieved context. Rebuild the index or
replace the previous entries for each PDF when importing it again, because the
number of chunks can change. The parser reads the text layer of unencrypted PDFs.

### Chunk Configuration

Control how text is split into chunks:

```go
cfg := parser.ChunkConfig{
    MaxChunkSize: 1000, // in Unit
    Overlap:      200,  // in Unit, must be < MaxChunkSize
    Unit:         parser.ChunkUnitChars, // or parser.ChunkUnitApproxTokens
}
if err := cfg.Validate(); err != nil { // call at API boundaries instead of
    return err                         // relying on ChunkText's silent fallbacks
}

p := &parser.TextParser{Cfg: cfg}
```

`ChunkUnitApproxTokens` sizes chunks in approximate tokens using
`approxTokenChars = 4` characters per token, a rule of thumb for English BPE. It
under-counts CJK: one token is roughly one to one-and-a-half Chinese characters,
so a chunk configured as 1000 approximate tokens holds about 1000 characters but
closer to 700 to 1000 real tokens. CJK chunks therefore come out larger in token
terms than configured. With a hard token ceiling and a CJK corpus, lower
`MaxChunkSize`, or use `ChunkUnitChars` and size it yourself.

### Integration with RAG Pipeline

Parse documents and add to a knowledge base:

```go
// Parse
p := &parser.WordParser{Cfg: parser.DefaultChunkConfig()}
docs, _ := p.Parse(ctx, file, "manual.docx")

// Index
index := rag.NewInMemoryIndex()
index.AddDocuments(ctx, docs)

// Query
results, _ := index.Query(ctx, "installation steps", 5)
```

## Vector Store Backends

The `rag` package supports multiple vector store backends for document retrieval:

| Backend | Description | Use Case |
|---------|-------------|----------|
| `InMemoryIndex` | Simple linear scan, no external dependencies | Prototyping, small datasets |
| `QdrantIndex` | Qdrant vector database backend | Production, large-scale retrieval |
| `QdrantTextIndex` | Auto-embeds text then stores in Qdrant | Production with automatic embedding |

### InMemoryIndex

`InMemoryIndex.Query` requires a positive `topK`. A positive value larger
than the index size returns all available documents.
The index does not compute relevance, so results have a zero `Score`
even if the documents came from a previous search. `AddDocuments` leaves
the caller's scores unchanged.

```go
index := rag.NewInMemoryIndex()
index.AddDocuments(ctx, docs)
results, _ := index.Query(ctx, "search query", 10)
```

### QdrantIndex

```go
// Requires a *qdrant.Client from github.com/qdrant/go-client/qdrant
qdrantClient, _ := qdrant.NewClient(&qdrant.Config{Host: "localhost", Port: 6334})
index, _ := rag.NewQdrantIndex(rag.QdrantConfig{
    Client:     qdrantClient,
    Collection: "my-docs",
})
```

### QdrantTextIndex

Combines embedding generation with Qdrant storage — no need to pre-compute vectors:

```go
qdrantClient, _ := qdrant.NewClient(&qdrant.Config{Host: "localhost", Port: 6334})
embedder, _ := embedding.NewOpenAIEmbeddingModel(
    &embedding.OpenAICompatConfig{APIKey: os.Getenv("OPENAI_API_KEY")})
index, _ := rag.NewQdrantTextIndex(rag.QdrantTextConfig{
    Client:     qdrantClient,
    Collection: "my-docs",
    // EmbeddingModel and rag.Embedder are different interfaces: bridge them.
    // Passing embedder directly does not compile.
    Embedder:   embedding.AsEmbedder(embedder),
})
// AddDocuments automatically embeds text before storing
index.AddDocuments(ctx, docs)
```

### Result scores

`Document.Score` is normalized so that higher means more relevant across every
backend (Elasticsearch, Qdrant, MongoDB, Milvus). Milvus L2 and Qdrant Euclid
and Manhattan distances are negated; callers should use the returned score
directly. Scores have no common numeric scale across backends.

See [Qdrant query requirements](retrieval.md#qdrant-query-requirements) for
collection configuration and permissions.

### Reranked Retrieval

Improve retrieval precision by wrapping an Index with a Reranker:

```go
rerankedIdx := rag.NewRerankedIndex(baseIndex, myReranker, 3)
results, _ := rerankedIdx.Query(ctx, "search query", 5)
```

`RerankedIndex` overwrites `Document.Score` with the rerank score.

### LLM-based reranking

`rag.NewLLMReranker` turns any `ChatModel` into a `Reranker` via
structured-output judging, with a per-(query, document) score cache:

```go
rr := rag.NewLLMReranker(cm,
    rag.WithLLMRerankerDocChars(500),      // per-document excerpt, truncated by rune
    rag.WithLLMRerankerPromptRunes(24000), // whole-prompt bound (default 24000)
    rag.WithLLMRerankerCacheMax(1000),     // default 512; overflow drops the cache
)
idx := rag.NewRerankedIndex(baseIndex, rr, 3)
```

The prompt bound shrinks the per-document budget rather than dropping candidates,
because a dropped candidate would score 0 and sink in the ranking. It counts
the instruction, query, labels, line breaks and any truncation marks. Cached
scores need no prompt space. If even one rune per nonempty uncached document
cannot fit alongside the fixed text, reranking returns an error before calling
the model. Increase the limit, shorten the query or fetch fewer candidates.

Document text
is interpolated into the judge prompt as-is, so adversarial corpus content can
influence scores. Compared with a real cross-encoder this costs more latency and
tokens per uncached batch, and the scores are only as calibrated as the judge
model.

## Reading images (upstream #2114)

The Read tool returns image files as base64 `DataBlock` results. The nine
extensions in `imageMediaTypesByExt` are `.png .jpg .jpeg .gif .webp .bmp .tiff
.tif .ico`. They come back as images instead of mojibake text, on both the host and
workspace-backend paths. PDF page rendering is not supported (it would require
a rasterizer dependency).

Every image response also carries a leading text placeholder such as
`[shot.png: image/png, 12345 bytes]`. The agent's tool pipeline is string-based,
so without the placeholder an image-only result would reach the model as an empty
string and read as an empty file.

Whether the model actually sees the pixels depends on the provider:

| Provider path            | What the model receives                  |
| ------------------------ | ---------------------------------------- |
| OpenAI **Responses** API | native `input_image` parts (upstream #2389) |
| Chat Completions, Anthropic, Gemini, DashScope | the text placeholder only |

Nothing wires the model's capabilities into the tool layer yet, so Read cannot
decline to return an image for a model that cannot see it, and the model gets the
placeholder. The data is already in the repo: bundled model cards carry
`InputTypes` and `ModelCard.SupportsImages()`. `model.ResolveContextSize` can look
up a card through `ModelNamer`, but most provider adapters do not implement that
optional interface.
Upstream additionally checks a `model_input_types` field this repo does not
have.

Images larger than `tool.MaxInlineImageBytes` (256 KB of raw file bytes) are
reported as text instead of inlined. The token estimator decodes base64 back to
raw bytes and divides by four: `model.countTokensByBytes` adds `len(base64) * 3 / 4`
and the total is then divided by 4. An inlined image therefore costs roughly
fileSize/4 tokens. 256 KB is about 64k tokens, already a large fraction of a
context window, and a 1 MB screenshot would be about 250k tokens and trigger an
immediate compression.

`ToolResultBlock.Output` can be a plain `string` or a `[]message.ContentBlock`.
`GetOutputText()` returns the string or the first text block; inspect the block
list to consume all text and media.

When collecting a tool stream with `tool.CollectStream`, text and base64 data
fragments can be values or pointers. Fragments with the same nonempty ID and
block type merge into a value at the first fragment's position. URL sources,
blocks without IDs and single fragments keep their original representation.

## Agent-driven compression (upstream #2143)

```go
a := agent.NewUnifiedAgent("bot", "...", cm,
    agent.WithToolkit(tk),
    agent.WithContextConfig(&agent.ContextConfig{
        TriggerRatio: 0.8, // automatic compression fires here
        // AgentDrivenTriggerRatio: 0.4, // default is TriggerRatio/2
    }),
    agent.WithAgentDrivenCompression(), // registers the compress_context tool
)
```

The model can call `compress_context` itself when history grows unwieldy,
instead of waiting for the automatic token-threshold compression.

Three things to know:

- It compresses at a lower threshold than the automatic path
  (`ContextConfig.AgentDrivenTriggerRatio`, default `TriggerRatio/2`). At the same
  threshold the agent would always compress first and the model could never
  trigger the tool.
- The reply reports what happened. When the context is still below that threshold
  the tool says nothing was compressed, rather than claiming success on a no-op.
- It runs sequentially and needs no confirmation. The tool rewrites the shared
  message history, so it is `ConcurrencySafe: false` and never joins a parallel
  tool batch, and it returns an allow decision so an ASK-mode permission engine
  does not stall every model-initiated compression.

The compression split keeps unfinished tool calls out of the summarized portion.
When the model calls `compress_context` from inside the acting loop, the assistant
message holding the batch's tool calls is already in the context, and summarizing
it would orphan the results that land moments later.

For custom pipelines, wire it manually with `tool.NewCompressContextTool(fn)`,
where `fn` is a `tool.CompressFunc` returning a `tool.CompressionResult`:

```go
tk := tool.NewToolkit(
    tool.ReadTool(),
    tool.NewCompressContextTool(func(ctx context.Context) (tool.CompressionResult, error) {
        compressed, err := myCompressor.Run(ctx)
        return tool.CompressionResult{Compressed: compressed}, err
    }),
)
```

## Manual compaction

`UnifiedAgent.Compact` compresses the conversation on demand — the host-side
equivalent of a `/compact` command:

```go
compressed, err := a.Compact(ctx)
```

It runs the same structured-summary path as automatic compression but skips the
trigger-threshold check, and reports whether the context actually changed. The
automatic threshold itself is configurable as `ContextConfig.TriggerRatio`
(default 0.8); no separate option is needed.

Three things to know:

- It requires `WithContextConfig`. Without a context window and reserve target
  there is nothing to compact toward, and `Compact` returns an error.
- Call it between replies, never concurrently with an active `Reply` or
  `ReplyStream`: compaction rewrites the context the running reply is reading,
  and with [reply recovery](reply-recovery.md) enabled it would break the
  guarantee that a resumed reply sees exactly the context its checkpoint
  recorded.
- It emits no `compacted` event — that event only exists inside a reply loop —
  so hosts should use the returned bool. An empty conversation is a no-op
  (`false`, nil error), not an error.

Manual compaction composes with the experimental
[content-block compaction](context-compaction.md) splitter and runs through the
`OnCompressContext` middleware chain like the automatic path.

## Schema-guided argument repair (upstream #2496)

Tool-call arguments are repaired in two layers: malformed JSON goes through
syntax repair, and **every** call is coerced toward the tool's input schema —
quoted numbers (`"limit":"5"` → `5`), stringified booleans, lone values
wrapped into arrays, stringified objects parsed. Coercion never drops keys;
uncoercible values reach JSON-Schema validation unchanged and fail loudly.

## Read cache in workspaces (upstream #2092)

The read cache validates freshness against the filesystem that served the read:
backends implementing the optional `tool.BackendStatter` interface provide their
own mtime (`workspace.ToolBackend` does, via POSIX `stat`), and backend writes and
edits invalidate cached copies, so `Read` followed by `Edit` works in a
workspace.

The path passed to that `stat` must name the same file `ReadFile` read, and the
correct spelling is backend-specific (`workspace.ExecPathResolver`):

| Backend | Path spelling | Confidence |
|---|---|---|
| Docker, AppleContainer | absolute in-sandbox path | Verified. `docker exec` has no `-w`, so a relative path would resolve against the image WORKDIR |
| Daytona | absolute in-sandbox path | Commands run in the sandbox toolbox; `ExecPath` resolves relative paths against `/home/daytona`. See [Daytona](daytona.md) |
| K8s, bubblewrap | caller-relative path | By design. bubblewrap binds its host root to `/`, so an absolute `BasePath`-joined path would name a file that does not exist inside the sandbox |
| E2B | caller-relative path | Files explicitly select `user`; commands select the same user and `/home/user` as `cwd`. See [E2B](e2b.md) for template requirements |
| OpenSandbox | caller-relative path | File operations resolve against `WorkDir`; commands pass the same directory as execd `cwd`. See [OpenSandbox](opensandbox.md) |
| backends without `BackendStatter` | not applicable | Nothing is cached. A host `os.Stat` of a workspace-relative path is meaningless, or matches an unrelated host file |

A wrong spelling is not merely a wasted exec. It supplies a freshness key for the
wrong file, and the cache can then serve stale content as fresh.

## Stale writes on a shared workspace (experimental)

`Write` replaces a whole file. When two agents work on one workspace, each
with its own read cache, an agent writing from a copy it read earlier deletes
whatever the other agent wrote since. The read-before-write guard does not
catch this: the file was read, just not that version.
`ReadCache.SetRejectStaleWrites(true)` adds the check:

```go
rc := tool.NewReadCache(0, 0)
rc.SetRejectStaleWrites(true)
a := agent.NewUnifiedAgent("cloud", prompt, m, agent.WithReadCache(rc), agent.WithToolkit(tk))
```

* `Read` records the SHA-256 of the content it returned
  (`ReadCacheEntry.Hash`). While the check is on it always reads the file
  instead of serving a cached copy, so a change that keeps the modification
  time is still seen.
* `Write` over an existing file is refused unless its current content is the
  version the cache recorded, or the write leaves the content unchanged. The
  refusal tells the model to read the file again; creating a new file needs no
  read, and the existing guard still asks for a read of a file never read.
* `Edit`, `MultiEdit` and `ApplyPatch` apply to the current content and are
  not refused. When they edited the version the cache knew, their result
  becomes the known version, so the agent can follow its own edits with more
  edits or a write; otherwise the entry is dropped and the agent reads before
  its next `Edit`, `MultiEdit` or `Write`. A `Write` drops cached entries as
  before (on the host path all of them), so the agent reads again before
  changing a file after writing it.

The check runs just before the write and is not a lock. Files changed by
other means, such as a shell command, are seen through their content only
when the agent next writes them. Give each agent its own cache: agents that
share one cache share what they have seen. The setting is configuration, not
state, and is not saved with the cache's JSON; versions are, and entries saved
before versions existed vouch for none, so the first write after loading them
asks for a read. `Read` records the hash whether or not the check is on, so
turning it on mid-session works from the versions read so far; edits made
while it was off did not update the cache, and a later write may ask for a
read.

## WASM Sandbox

The CLI implementation enforces fuel, linear-memory, timeout, directory-grant, and output-capture settings through Wasmtime. Wasmer and wasm3 may be discovered, but execution with the default resource limits returns `ErrUnsupportedLimits`. Select Wasmtime explicitly and check both errors and result status. Empty `AllowedPaths` grants no host directories.

```go
rt, err := wasm.NewCLIRuntime("wasmtime")
if err != nil { log.Fatal(err) }
sandbox := wasm.NewSandbox(wasm.SandboxConfig{
    Runtime:        rt,
    MaxMemory:      64 * 1024 * 1024,
    MaxDuration:    5 * time.Second,
    MaxOutputBytes: 1024 * 1024,
})
result, err := sandbox.Run(ctx, "tools/transform.wasm", []byte(`{"text":"hello"}`))
if err != nil { log.Fatal(err) }
if result.ExitCode != 0 || result.OutputTruncated {
    log.Fatalf("WASM exit=%d, output truncated=%v", result.ExitCode, result.OutputTruncated)
}
fmt.Println(string(result.Stdout))
```

This is complementary to workspace sandboxing (Docker, K8s, etc.) — WASM provides lighter-weight isolation without requiring container infrastructure. See [Deployment](deployment.md) for more sandbox options.

## Permission System

Every tool execution goes through the permission engine:

| Mode | Behavior |
|------|----------|
| `Default` | Requires explicit allow rules or user confirmation |
| `AcceptEdits` | Allows file modifications, asks for shell commands |
| `Explore` | Read-only operations only |
| `Bypass` | Allows everything (for sandboxed environments) |
| `DontAsk` | Denies anything that would normally ask |

```go
permCtx := permission.NewContext(permission.ModeAcceptEdits)
a := agent.NewUnifiedAgent("bot", "...", cm,
    agent.WithPermissionContext(permCtx),
)
```

When a call needs confirmation, `ReplyStream` emits a `RequireUserConfirmEvent`;
answer it with `SubmitUserConfirm`, setting `ReplyID` to the event's `ReplyID`.
An answer naming another reply is dropped, as described for
[external results](#validation-permissions-and-recovery).

## Tool-level Middleware

Attach middleware to individual tools:

```go
type AuditMiddleware struct{}

func (m *AuditMiddleware) Wrap(ctx context.Context, name string, input map[string]any, next tool.ToolHandler) (any, error) {
    log.Printf("tool %s called with %v", name, input)
    return next(ctx, name, input)
}

myTool.AddMiddleware(&AuditMiddleware{})
```

## See Also

- [Architecture](architecture.md) — Tool system in the broader design
- [Middleware](middleware.md) — Agent-level middleware (including OnActing hook)
- [Deployment](deployment.md) — Workspace sandboxing for tool execution
- [Go Runtime Features](go-exclusive.md) — WASM sandbox details
