# API Stability & Production Hardening

This document states the stability guarantees of `agentscope-go` and tracks the
production-hardening status of the library.

## Versioning

The module path is `github.com/agentscope-ai/agentscope-go/v2`. The latest release
tag is `v2.0.13`. `v2.0.11` was the first tag declaring the community module path. Earlier tags
use `github.com/alanfokco/agentscope-go/v2`; upgrading requires the
[import-prefix migration](CHANGELOG.md#changed--repository-and-module-path-move).
Consumers import as:

```go
import "github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope"
```

Version `v2.0.13` requires Go 1.26.12 or newer. `v2.0.12` declares
Go 1.25.0. To upgrade, update your local and CI toolchains and rebuild deployed
binaries. On the Go 1.27 line use at least 1.27.5 for the corresponding
standard-library fixes. The module path and exported APIs are unchanged by
this toolchain upgrade.

## Stability tiers

- **Stable** (source-compatible within a major version): `message`, `model`,
  `agent` (UnifiedAgent), `tool`, `permission`, `formatter`, `errors`,
  `thread`, `thread/participant`, `thread/route`.
- **Experimental** (may change): `runtime`, `loop`, `app`, `service`, `openaiserver`, `realtime`,
  `tune`, `classifier`, `classifier/jev`, `classifier/bailian`, `classifier/openai`, `managedtask`,
  `replay/evalkit`, `event/streamcheck`, `agenttest/faults`,
  `providercontract` (test-only), `console`, `channel`, `channel/dingtalk`,
  `hub` (built-in sources), `skill` (`Store` partitions), `middleware/memory`
  (`FileStore` + `AgenticMemoryMiddleware`), `taskenvelope`, `tierrouter`, `embodied`, `managedloop`,
  and the schemas, prompts and default installation of the `transfer`,
  `assign_task` and `report` tools of `thread/participant`.
  These are the newer v3 infrastructure layers, harness tooling, the
  console/channel frontends, and the Phase 3 hub/skill/memory additions.
- **Internal** (`internal/...`): no compatibility guarantee; do not import.

Packages not listed above are unclassified. Treat them as Experimental until
they are graded. That list includes `workspace`, `schedule`, `rag`,
`rag/parser`, `middleware`, `storage`, `mcp`, `embedding`,
`audit`, `device`, `metrics`, `replay`, `bench`, `wasm`, `hotreload`, `a2a`,
`messagebus`, `pipeline`, `session`, `prompt`, `team`, `webui`, `access`,
`resilience`, `tracing` and `genome`. The 2026-09 sync batch added exported API to five of
them: `workspace.ExecPathResolver`, `schedule.TaskRemover`, `rag.Document.Score`
and `rag.NewLLMReranker`, `rag/parser` `Unit` plus `Validate`, and `middleware`
`WithRepetitionErrorThreshold` plus `WithRepetitionErrorHint`.

The opt-in `model.OpenAITextClient`, `PreparedTextRequest`, associated text types
and error sentinels are Experimental despite their placement in `model`. They
add a strict single-attempt primitive for [managed text tasks](docs/managed-task.md);
the existing required `ChatModel` interface and ordinary provider calls are unchanged.

The opt-in sandbox policy additions are Experimental despite their placement in
the Stable-tier `agent` and `tool` packages: `agent.WithSandboxPolicy`,
`tool.CheckSandboxPolicy`, and the `tool.SandboxCapabilities` /
`tool.SandboxCapabilityDeclarer` capability surface. The
`tool.OrchestratorConfig.Policy`/`.Sandbox` fields pre-date this addition and
keep their signatures; the orchestrator's policy decisions now follow the same
capability-based rules (a behavior change for restrictive policies). The
`sandbox` package's light
command backends (`SeatbeltSandbox`, `LandlockSandbox` and the
`agentscope-landlock-exec` helper) are Experimental as well. They add
call-level policy enforcement and per-command kernel confinement without
changing the required `Tool` interface or existing defaults: agents and
orchestrators without a policy behave exactly as before. The policy check is
fail-closed: tools that declare no capabilities (including host external/MCP
tools) are denied under `AllowExec=false` or `NetDisabled`; hosts opt in by
implementing `tool.SandboxCapabilityDeclarer`. `sandbox.NetUnspecified` is the
network zero value (no restriction requested), and `sandbox.AutoSelect` now
fails closed on a provider Create/Setup error instead of silently downgrading
to noop.

Stable means source-compatible for documented usage. It does not mean
value-compatible. Two Stable-tier contracts changed behavior in the 2026-09 sync
batch without changing a signature, so neither breaks compilation; both are
recorded as `BREAKING (behavior)` in `CHANGELOG.md`.
`message.ToolResultBlock.Output` may now hold a `[]message.ContentBlock`, so read
it with `GetOutputText()` or a comma-ok assertion, since a bare `.(string)`
panics on an image tool result. `tool.ReadCache.Get*` return copies, so mutating
the returned entry no longer affects the cache.

## v2.0.11 behavior and compatibility

- `tool.AskUserTool()` is an opt-in external tool. Its typed question/answer
  values and the optional `InputValidator` and `ExternalResultValidator`
  interfaces add APIs without changing the required `Tool` interface.
  Use `UnifiedAgent.ReplyStream` with a permission context and a host that handles
  external execution and permission confirmation. `Reply`, the loop bridge and
  the stock console do not supply an AskUser UI. `ModeDontAsk` denies AskUser;
  explicit permission rules remain effective in other modes.
- Restored submitted tool calls now check the current toolkit, permissions and
  input before handoff. Calls whose tool is missing, inactive or no longer
  external become error results. Invalid successful answers become error
  results; `SubmitExternalResult` still returns no error. Hosts should inspect
  the terminal event and must not mutate submitted results afterward.
- External result metadata survives agent state and event reconstruction.
  Multi-block external outputs retain all blocks in recorded state; supported
  text/data events preserve their order, subject to the existing event data cap.
  A normal single-text result retains its string representation; resumed
  results retain their submitted representation. `GetOutputText()` returns only
  the first text block of a block list; inspect `Output` to read every block.
- Anthropic/Gemini formatters omit empty text and hints while retaining supported
  hint media and sender names after filtering. Whitespace is preserved. Gemini's
  model adapter separately omits empty ordinary/system text; it does not gain
  general multimodal hint support.
- `console.Launch` returns `context.Canceled` or `context.DeadlineExceeded` when
  its caller context ends at a prompt, confirmation or active reply. SIGINT
  during a reply still interrupts only that reply. A caller-owned reader blocked
  on I/O may outlive Launch; its owner must close it to release the read.

The [upstream comparison](docs/design/upstream-sync-v2.0.11.md) records the selected
ports and deferred work, including realtime/TUI, SOP and model-context wiring.

## v2.0.12 execution and retrieval behavior

- `permission.Decision.Origin` adds typed provenance for the Default fallback Ask.
  It does not change permission behavior. That branch adds `origin: default_ask`
  to JSON; missing/unknown origin remains ineligible for shadow advice. Whole-value
  comparisons and strict JSON schemas may need updating. See the
  [advisory example](docs/permission-advisory.md).

- **Permission middleware behavior change:** existing host `OnCheckPermission`
  implementations now run on eligible fresh interactive UnifiedAgent tool calls.
  Defaults without middleware remain unchanged. See [middleware coverage](docs/middleware.md#oncheckpermission)
  for the exact included/excluded paths, read-only input contract and failure behavior.

- Experimental `service.NewScoped` requires both an owner-scope resolver and a
  context-aware factory; `New`, `Config` and `AgentFactory` remain compatible.
  Owner metadata and pending confirmations are in memory only. Host
  authentication, tool permissions, saver namespaces and external-resource
  lifetimes are separate contracts. Scoped replies are serialized per session
  until accepted cores return; cancellation does not revoke admitted work.
  The ID-only confirmation payload does not distinguish reused call IDs within
  one live reply. See [scoped service](docs/scoped-service.md) for limits.

- `pipeline.TeamPipeline` / `TeamRun` are Experimental. Stage 1 provides serial
  named-member delegation, validated participant interactions and final text
  results. Factories own fresh agents per run, with member history retained
  within that run. Cancellation joins accepted cores before reuse; detached
  tool work and durable team recovery are outside the contract.
  See [TeamPipeline](docs/team-pipeline.md).

- `pipeline.GoalPipeline` and its Agent adapters are Experimental. The first
  stage runs bounded, non-interactive executor-verifier checks with a run-local
  goal; it does not add persistent goal storage or HITL resume.
  `agent.UnifiedAgent.GenerateStructuredResponseWithUsage` and its
  `StructuredResponse` result are Experimental additions within the Stable
  agent package. See [the contract and limitations](docs/goal-pipeline.md).

- `UnifiedAgent.Compact` is Experimental despite its placement in the
  Stable-tier `agent` package. It triggers the existing structured-summary
  compression on demand, skipping the trigger threshold, and reports whether
  the context changed. See [manual compaction](docs/tools.md#manual-compaction).

- `agent.WithContentBlockCompaction` is Experimental despite its placement in
  the Stable-tier `agent` package. With context compression configured, it opts
  into retaining recent complete tool exchanges inside accumulated assistant
  messages. Defaults, required interfaces and checkpoint schemas are unchanged;
  oversized/no-prefix cases keep the wholesale emergency fallback. See the
  [compaction policy and provider limits](docs/context-compaction.md).

- `agent.Conversation` (`UnifiedAgent.NewConversation`) is Experimental despite
  its placement in the Stable-tier `agent` package. It adds a persistent turn
  kernel — queued input, mid-turn steering, Interrupt and queued compaction —
  on top of the one-shot reply API. While a conversation is active, direct
  `Reply`/`ReplyStream`/`ResumeReplyStream` calls are rejected; `Close`
  releases the agent. Per-turn reply semantics and event contracts are
  unchanged; the conversation operation and event vocabulary may still evolve.

- `tool.ShellManager` and the `Shell`/`ShellStdin` tools are Experimental.
  They add persistent shell sessions (POSIX only) with cross-call state,
  stdin interaction and head/tail-bounded output. The tool names, session
  semantics and result schema may still evolve.

- `managedtask.Executor` is a separate fixed-deployment, plain-text, non-streaming,
  tool-disabled boundary with host disclosure/qualification, trustworthy context
  bounds, finite local admission/retries and frozen terminal accounting. Unknown
  usage/cost stays explicit and strict budgets are rejected. It does not cover
  ordinary Agent/helper paths or distributed quotas. Local fixtures are
  not production quality evidence; cleanup can outlive cancellation. See the
  [managed task guide](docs/managed-task.md).

- Experimental `managedtask.Router` adds task-owned weighted pools, optional guarded
  Choice classification, explicit defaults/fallbacks and shared task admission,
  deadlines, attempt limits and accounting. Qualification/disclosure/context checks
  apply to each candidate; no strict monetary budget or live quality/savings claim
  is supplied. `classifier.DispatchClassifier` is opt-in; ordinary `Classify` is
  compatible. See the [routing guide](docs/managed-routing.md).

- Experimental `tierrouter.ChatRouter` adapts three-tier operation routing to
  ordinary buffered `ChatModel` calls. It supports plain-text fake deployments,
  dispatch and result-admission epoch/TTL guards, and process-local idempotent
  replay. It does not govern streaming, tools, multimodal/helper paths, real
  provider error evidence or durable response recovery. The exercised Agent
  configuration disables streaming, Agent fallback and additional retries.
  See the [three-tier routing guide](docs/tier-routing.md).

- Experimental `embodied` adds observation, structured-plan and simulated
  action-admission contracts. It composes `taskenvelope`, persists action
  bindings and controller evidence, and revalidates current state before
  dispatch/replay/recovery. Hosts own plan ordering and current world state.
  It does not fetch media, control hardware, schedule plans automatically or
  provide real-time, exactly-once or physical-safety guarantees. See
  [embodied contracts](docs/embodied-contracts.md).

- Experimental `managedloop` implements the `ManagedLoop` interface of #337 for
  plain agents. The log of a session is its only state, and its format may
  change. The package has no `Store` that survives the process. Goals, workflows,
  background agents that an agent starts, compaction and deletion are not
  implemented. `Server` trusts its callers; `Guard` adds the access rules, and
  signing in belongs to the host. See [the guide](docs/managed-loop.md).

- **Stable `thread`, `thread/participant` and `thread/route`:** `thread` lets
  a cloud participant and an edge participant share one session through an
  append-only log with one foreground owner, guarded owner/epoch writes,
  transfer, background tasks and scheduled summaries; its log has no privacy
  classes. One Coordinator process per log (`FileStore` takes no file lock).
  `thread/participant` adapts a `UnifiedAgent` or a team master and provides
  the thread tools. `thread/route` picks each query's owner: three modes, host
  rules and an optional classifier whose failure or timeout falls back to the
  mode's default. Some exported fields and signatures use types from packages
  that are not Stable: `event` and `types` in `thread`, `event`, `loop.Hook`
  and `pipeline.TeamMember` in `thread/participant`, and `classifier` in
  `thread/route`. Those types keep their own tier, and the API gate does not
  report their changes for the `thread` packages. See
  [Main Thread](docs/main-thread.md).

- **The `transfer`, `assign_task` and `report` tools of `thread/participant`
  are still Experimental as the model sees them.** Their descriptions, input
  schemas and result texts may change in any release. So may the sentence that
  invites a transfer in `SystemPromptSection` (the function and the
  `PrepareOptions` method), including whether it is there, and whether the three
  tools are installed by default. The run that the graduation rests on had them
  off. Their Go API is Stable: `Host.Transfer`, `Host.Assign` and `Host.Report`,
  `TransferRequest`, `AssignRequest`, `ReportRequest` and `Brief`, and the
  tool-name constants. The other thread tools, `publish_artifact`,
  `thread_read` and the opt-in `event_read`, are Stable with the package. A host
  that must not depend on the default names its tools in `PrepareOptions.Tools`,
  or in `TeamConfig.Prepare.Tools` for a team master. The API gate does not see
  changes to schemas, prompts or defaults.

- **What the Main Thread graduation rests on.** Repository tests run offline
  with scripted participants. In a live run on 12 new long coding tasks, with
  only the host switching sides, Main Thread scored 29.1 points of 100 higher
  [+13.1, +44.2] than a summary handoff at each switch, at 0.92 times its cloud
  cost [0.76, 1.09]. Scores are the share of hidden tests passed after up to
  three rounds of compiler errors; brackets are 95% CIs over tasks. The size of
  the lead is less certain: a session that does not build scores 0, and 7 of
  Main Thread's 36 sessions and 15 of the handoff's did not. Over the sessions
  that built, the lead is +17.3 [+10.8, +23.5]. That was computed afterwards and
  is only an indication. The run used one edge model (`Qwen3.5-4B`, 8K window),
  one cloud model (`gpt-6-luna`), one workstation and one kind of task. Not
  shown or not measured:
  - a lead with the transfer, assign and report tools on, which is the default:
    two older runs showed none;
  - that the cost equals the handoff's: the interval above includes 1 and goes
    up to 1.09, so the run shows no increase but does not prove parity. A run on
    DeepSeek failed its cost condition at 1.67 times [1.29, 2.06]. That was
    before #313, and it was not run again;
  - the effect of responses that stop at their output limit. With model
    streaming, which is the default, such a response ends the reply with an
    error, and a user request the edge was answering then moves to the cloud if
    it is available. The evaluations ran without streaming and let a tool call
    cut off at the limit fail without ending the reply. The library no longer
    does that without streaming either (#293). In the run above, 35 of Main
    Thread's edge responses stopped at the limit, in 17 of its 36 sessions;
  - `TeamParticipant`, classifier routing, latency on a device and privacy.

  All live evaluations, including those that failed their conditions, are in
  [Main Thread design](docs/design/main-thread.md#17-evidence).

- The thread seams (`WithForkCapture`, `ForkSnapshot`, `ForkRequest`,
  `ForkResult`, `ForkSummary`, `ApplySummary`, `SummaryApplyOptions`,
  `OfferSummary`, `SummaryOffer`, `AgentState.SummaryOffer`, `CompactStrict`,
  `CompactStrictOptions`, `ContextConfig.ThreadSummaryTokens`,
  `SetThreadSummaryTokens`, `ApplyThreadUpdate`, `ThreadUpdate`,
  `PeerSummary`, `AgentState.PeerSummary`, `AgentState.ThreadCursor`,
  `WithBoundaryInput`, `BoundaryInput`, `WithThreadInput`, `ThreadView`,
  `ThreadSeqOf`, `ThreadSeqMetadataKey`, `ThreadEventInputInjected`,
  `ErrReplyInProgress`, `ErrNoForkSnapshot`, `ErrStaleSnapshot`,
  `MarkHandedOff`, `WithExclusiveTools`, `SubmitExternalResultContext` and
  `SubmitUserConfirmContext`) are Stable opt-in additions to the `agent`
  package. `types.ReplyHandedOff` is Stable with them, although the rest of
  `types` is not graded and the API gate does not check it. The seams let a host
  run several agents over one shared log (proposed in
  [issue #117](https://github.com/agentscope-ai/agentscope-go/issues/117))
  and are inert unless used: an agent that never uses them sends the same
  requests and writes the same checkpoints as before. The between-replies
  seams refuse with `ErrReplyInProgress` while any reply core still runs,
  even after its event stream closed; a host that cancels a reply must let
  its core finish first. A `ReplyHandedOff` end cannot be swallowed by
  `OnReply` middleware; `TeamRun` treats it as a normal end and the goal
  pipeline as not completed. The loop bridge honors `WithExclusiveTools` per
  batch but has no handed-off end.

- `agent.WithPlanAfterLatestInput` is an Experimental addition to the
  `agent` package and changes only where the plan message sits in the model
  input. Its effect on answer quality has not been measured.

- `tool.ReadCache.SetRejectStaleWrites`, `ReadCache.RejectsStaleWrites` and
  `ReadCacheEntry.Hash` are Experimental. The check is off by default; `Read`
  records the hash either way. The check is not a lock and covers the
  built-in Write tool; files changed by other tools are seen only through
  their content. See
  [stale writes](docs/tools.md#stale-writes-on-a-shared-workspace-experimental).

- `model.WithCanonicalReplay` (for `ConnectivityAwareModel`) and
  `FallbackChatModel.CanonicalReplay` are Experimental additions to the
  Stable-tier `model` package and off by default; while they are off,
  requests and stored messages are unchanged. They mark tool calls in
  `ToolCallBlock.Extra` (`agentscope_writer_rank`), which is stored with
  messages and checkpoints, and rewrite only the copy of the history sent to
  a more preferred model. Measured on one cloud model, one local model and
  `write_file` only, on buffered `Chat` calls. See
  [canonical replay](docs/edge-deployment.md#replaying-the-local-models-tool-calls-experimental).

- Experimental `evalkit.Runner.RunManagedLoad` evaluates the managed entry point
  directly with independent scoring and all-arrival/cost reporting. It creates no
  qualification records; offline fixtures and opt-in live quality pilots are
  distinct evidence. Late callbacks may outlive observation and incomplete costs
  remain unknown. See the [evaluation guide](docs/managed-routing-evaluation.md).

- **Streaming behavior change (#17):** without middleware, `ReplyStream` now
  uses provider `ChatStream` for normal rounds and forced finalization; `Reply`
  drains that path. Text/thinking deltas precede `ModelCallEnd`. Use
  `agent.WithModelStreaming(false)` for buffered compatibility. Legacy middleware
  chains remain buffered to preserve response filtering. Incomplete streams fail
  before tool execution, and `Reply` returns terminal reply errors. See
  [streaming contracts](docs/streaming.md) for provider and helper-path limits.

- `UnifiedAgent` matches host answers by reply ID as well as tool-call ID. A
  confirmation or external result whose `ReplyID` names another reply is
  dropped, and the call keeps waiting; `SubmitUserConfirm` and
  `SubmitExternalResult` still return no error. Set `ReplyID` to the request
  event's `ReplyID`. An empty `ReplyID` matches by tool-call ID only, without
  protection against IDs repeated across replies (the `app` and legacy
  `service` confirm endpoints send none). `ResumeReplyStream` asks again
  under the checkpoint's reply ID. Calls within one
  reply are still told apart by tool-call ID alone. A waiter whose reply
  context ended before it reads takes no queued answer.
- Synchronous `Reply` checks caller cancellation after draining events and again
  before returning state, and only selects the current reply ID. Cancellation
  returns a nil message and a recognizable context error; earlier replies are
  never returned as the new response. Partial recorded state is retained.
- Agent retry/fallback waits honor cancellation in both UnifiedAgent and the
  loop bridge. This does not control hidden retry policies in custom wrappers.
- Tool-result wire rendering retains all text and bounded unsupported-media
  placeholders, with native image support preserved in Responses. This changes
  requests previously missing later blocks; `GetOutputText` retains its legacy
  first-text behavior. Token estimates include all tool-result text.
- Toolkit registration owns the slice container; callers cannot replace a
  registered tool by changing their input slice. Tool objects are still shared.
- Grep path ordering and per-file limits are stable across pages for an unchanged
  directory. Blank chunk windows are omitted; nonblank text is not trimmed.
- Embedding file caches skip oversized entries before eviction and atomically
  replace accepted JSON entries. A skipped same-key write returns nil and keeps
  the older value. Use content-addressed keys and treat writes as best effort.
- Qdrant adds typed metadata filtering without changing required Index methods.
  The experimental `evalkit.Runner.RunLoad` joins versioned tasks with scheduled arrivals
  and separate scoring. Existing TaskSpec JSON and YAML field names remain unchanged.
  Execution failures cannot pass scoring, and workspace cleanup waits for actual
  core/tool completion; uncooperative code can delay `RunTask` cancellation.

See [retrieval](docs/retrieval.md), [quality/load testing](docs/benchmarks.md) and
[the delivery contracts](docs/design/managed-inference.md) for API and lifecycle
limits. Shared governance across ordinary Agent/helper paths remains proposed.

## v2.0.12 bounded tool dispatch behavior

- Experimental `agent.WithToolConcurrencyLimit(n)` opts UnifiedAgent replies into
  a positive execution width; invalid configured widths panic during construction.
  Defaults and required interfaces are unchanged. Cancellation records
  never-admitted calls as interrupted/finished while admitted operations retain
  actual outcomes and ownership until return. Original result ordering, sequential
  interactive/unsafe barriers, reply recovery and checkpoint schema/safe points
  are retained. Queued/result storage is still proportional to the batch; this is
  not a cross-agent or deployment-wide quota. The loop bridge remains sequential.
  See [bounded dispatch](docs/tools.md#bounded-tool-dispatch-experimental).

## v2.0.12 reply recovery behavior

- `WithReplyRecovery` opts UnifiedAgent into typed built-in reply budgets,
  explicit `ResumeReplyStream`, fail-stop persistence and exclusive reply state
  until actual core completion. Middleware may invoke its reply handler at most
  once; calls after its output closes are rejected. Pending tools retain their
  unfinished iteration on resume and pass current validation. See the
  [reply recovery guide](docs/reply-recovery.md).
- `WithDurableApprovals` opts streaming replies into an independent file
  format and single-call approval protocol. It requires reply recovery,
  current host permissions and an `InterruptSaver`. Existing checkpoint
  formats and savers are unchanged. See [limits and recovery](docs/reply-recovery.md#durable-local-approvals).
- Ordinary checkpoints keep schema 1; recovery checkpoints use schema 2 and
  budget snapshot version 1; checkpoints of agents holding thread state
  (`AgentState.PeerSummary` or `ThreadCursor`) use schema 3, which takes
  precedence. Older loaders reject schema 2, and loaders before schema 3
  reject schema 3. New loaders accept older conversation state, but explicit
  recovery requires its typed snapshot.
  Use a pre-recovery checkpoint or fresh conversation when rolling back; do not
  remove counters to bypass resume validation. `SaveCheckpoint` returns errors;
  legacy `Checkpoint` still logs them. Recovery does not provide exactly-once
  tool execution or a reservation against concurrent physical spending.
- **Behavior change (#207):** a reply with new input no longer asks again
  about calls a restored checkpoint left awaiting approval or an external
  result, as a plain restore (`WithState`, then `Reply` or `ReplyStream`) did
  in v2.0.12 and earlier. It closes the agent's calls that have no result and
  are not marked finished, with an `interrupted` result before the input: a
  call awaiting approval did not run, and any other call's outcome is unknown
  (a result the host returns now for a submitted external call is not
  recorded). The texts follow the restored state: a call restored as awaiting
  approval from a state the host saved during the wait may have been approved
  and run before the process stopped.
  Answers queued between replies are then dropped. Nothing is closed while
  another reply core of the agent is still running. To continue such calls, use
  `WithReplyRecovery` and `ResumeReplyStream` before sending new input;
  checkpoints written without recovery cannot be resumed, so the next reply
  with input closes their calls. Recorded as `BREAKING (behavior)` in
  `CHANGELOG.md`.

## Error handling

Errors are structured `*errors.AgentError` (category + code + retryable +
optional `RetryAfter`) and are `errors.Is` / `errors.As` compatible. Match
sentinels such as `errors.ErrModelRateLimited`, `errors.ErrToolDenied`,
`errors.ErrLoopMaxIters`, `errors.ErrBudgetExceeded`. `model.IsRetryableError`
honors the typed `Retryable` flag; `errors.RetryAfterOf` extracts a throttle delay.

## Construction contract

Constructors validate inputs and **panic on programmer error** (mirroring
`message.NewMsg`): e.g. `agent.NewUnifiedAgent` panics on a nil model or empty
name. Explicit `WithToolConcurrencyLimit` widths must also be positive. These
indicate misuse, not runtime conditions — fix the call site.

## Production hardening status

Landed:

- **Security:** bash read-only classification rejects write redirects (was an
  auto-allow bypass); curl/wget removed from the read-only allowlist; opt-in
  workspace-root jail for file tools; WebFetch SSRF guard (blocks
  loopback/private/link-local incl. cloud metadata); MCP subprocesses run with a
  minimal env instead of inheriting parent secrets; credentials kept out of URLs
  and redacted in logs.
- **Reliability:** retries honor 429/`Retry-After` with ctx-aware full-jitter
  backoff; ordered `FallbackChatModel` chain; single-probe half-open circuit
  breaker; per-tool timeout + result cap.
- **Concurrency:** SSE/loop/turn/session event sends are cancellation-aware
  (goroutine-leak fixes); manager/scheduler/task snapshots avoid torn reads;
  `permission.Engine` and `pipeline.MsgHub` are mutex-guarded.
- **Streaming:** long streams are no longer truncated by the client's whole-request
  timeout; `ChatResponse` carries `Error` and `StopReason`.
- **Durability:** `storage.FileStorage`, runtime file-session saves, and selected
  write paths use `fsutil.WriteFileAtomic` (temp + file fsync + rename). This is
  not universal: replay FileStore, local backend writes, and
  local Edit/MultiEdit/ApplyPatch still use `os.WriteFile`.
- **Budgets:** token and duration budgets are enforced on the loop path.
- **Ops:** HTTP servers set `ReadHeaderTimeout`/`IdleTimeout`/`MaxHeaderBytes` and
  cap request bodies; `/healthz` + `/readyz`; graceful `Shutdown`; reference
  Dockerfile.
- **Observability:** OTEL span attributes recorded; label-aware in-memory metrics;
  sandbox execution events (`tool_exec_start`/`tool_exec_end`/`tool_policy_denied`).
- **Audit:** structured `audit.Logger` interface with InMemory/File/Multi/Nop
  implementations; the orchestrator records every tool execution, permission
  denial, and sandbox policy decision.
- **Process isolation:** on Unix, child processes run in a dedicated process group
  (`Setpgid`); timeout kills that group, reducing orphaned children. The shared
  `internal/procgroup` helper provides this for both tool execution and the
  sandbox backends (noop/seatbelt/landlock). This is not a process-count limit,
  and Windows does not use this process-group mechanism.
- **Interpreter attack detection:** `CheckInterpreterAttack` detects dangerous
  API calls hidden inside `python -c`, `node -e`, `perl -e` and similar. Eight
  interpreter binary names cover six languages (`python`, `python2` and `python3`
  count once). There are 27 dangerous-API patterns; Lua and PHP match only the
  three language-agnostic ones.
- **Sandbox policy checks:** the orchestrator and the UnifiedAgent default reply
  path check every call against the configured `sandbox.Policy` using the
  resolved tool instance: capability declarations (exec/network/write) with
  fail-closed defaults for undeclared tools, content-aware read-only
  classification, and DenyPaths/FSWorkspaceOnly path checks across file and
  search tools. These checks are not a complete isolation boundary: shell path
  extraction is heuristic, host-level egress allow-listing and resource limits
  need separate enforcement, and policy configuration alone does not route
  execution through `Sandbox.Execute`; use and validate a workspace backend or
  the experimental light sandboxes.
- **Write hardening:** the local Write tool has a 10 MB input-size cap, atomic
  replacement via `fsutil.WriteFileAtomic`, and executable-extension
  bypass-immune ASK (.sh/.py/.exe etc.). Other file tools and backend paths
  have different persistence behavior.
- **Testing:** fuzzers for the safety parsers and JSON decoder; CI fuzz smoke +
  coverage.

- **Edge & Embedded Intelligence:** ConnectivityAwareModel (cloud/local routing
  via circuit breaker), PubSub interface + MQTT adapter (build tag: mqtt),
  Device framework (Serial/GPIO/CAN/I2C pure-Go drivers + DeviceTool + Watchdog +
  SensorMiddleware), cross-arch CI (arm64/arm/mips64le/riscv64), binary ~6MB.

### Upstream sync batch (2026-09, Python 8/14–9/7 window)

Per-PR mapping is in the commit bodies.

- **Scheduler correctness (#2442):** `POST /api/schedule` validates cron
  expressions before persistence (standard five-field cron with steps/ranges/
  lists/names plus legacy aliases); invalid or never-firing expressions are
  rejected with HTTP 400. The old parser silently folded anything unknown
  into an hourly interval.
  - Next-fire arithmetic is rebuilt from local calendar fields with
    `time.Date`, never `time.Truncate`. `Truncate` aligns to absolute
    (UTC-based) boundaries, so in zones with a non-hour UTC offset
    (Asia/Kolkata +5:30, Asia/Tehran +3:30, Australia/Darwin +9:30, ...) it
    lands on local `HH:30` and **no** expression can ever match.
  - The scan window is 8 years, so a valid leap-day expression
    (`0 0 29 2 *`) is accepted, including from a year whose next 29 February is
    beyond the usual four (2100 is not a leap year, so from 2097 the next one is
    2104). `0 0 30 2 *` is still rejected as impossible. It remains a window,
    not a proof of impossibility.
  - A DST fall-back makes an ambiguous local hour resolve back onto itself
    (`time.Date` always picks the first occurrence), so every step carries a
    monotonic fallback; `next()` cannot spin.
  - **BEHAVIOR CHANGE:** the legacy `@every_*` aliases are now real cron
    expressions on the minute grid, so their fire times shift (e.g.
    `@every_5m` created at 10:03 fires at 10:05, and `@every_12h` means
    00:00/12:00). Schedules persisted before this change keep their stored
    expression but fire on the new grid.
  - Re-arm and cancel are serialized on a per-record lock with a re-arm
    sequence number: a `Cancel` that lands while a re-arm is in flight also
    cancels the freshly armed task, `Get`/`List` return copies (the callback
    rewrites `TaskID`/`Status` from another goroutine while HTTP handlers
    marshal them), the record is published before `Schedule` so a scheduler
    that fires synchronously cannot degrade a cron to a one-shot, and a fired
    task is dropped through the optional `schedule.TaskRemover` so a
    per-minute chain does not accumulate one dead entry per fire.
  - Because `Get`/`List` return copies, `PATCH /api/schedule/{id}` goes through
    `SchedulerManager.Update`, which mutates under the entry lock. Patching the
    returned copy used to answer 200 with a body the store never saw, and
    silently lost the ability to pause a chain via `{"status":"paused"}` (the
    re-arm callback reads that field).
  - Status is one-way. Pausing, completing, failing or blanking the status stops
    the re-arm chain, and `Update` refuses to set `active` again from any
    non-active status, including an empty one, so two PATCH calls cannot reopen
    the path. Only a record that is currently active has an armed task behind it.
    The route answers 409 with the reason rather than 200 with a body that
    disagrees with the store. Resuming means creating a new schedule.
  - `CreateScheduleRequest.RunOnce` is honored: the expression is still
    validated, but the schedule fires once at the next matching slot and does
    not re-arm; after that fire the record reports `completed` and its task
    entry is dropped. It was previously accepted by the API and read by nothing.
  - The status field is not validated against a vocabulary, so
    `PATCH {"status":"canceled"}` marks the record canceled without canceling the
    armed task, and the next fire still runs one chat before the chain stops. Use
    `DELETE /api/schedule/{id}`, which calls `Cancel`, to stop a schedule.
    Restricting the field to `{active, paused}` is tracked as follow-up work.
- **Concurrency (#2476):** `WakeupDispatcher.Wakeup` sends under the registry
  lock, closing a send-on-closed-channel race with `Unregister`.
- **Provider accounting (#2461):** xAI output usage adds
  `completion_tokens_details.reasoning_tokens` (xAI excludes them from
  `completion_tokens`; other OpenAI-family providers include them and are
  untouched to avoid double-billing).
- **Stream truncation (#2350):** Anthropic streams ending without
  `message_stop` surface `ChatResponse.Error` instead of ending silently, and
  Anthropic mid-stream `error` events (`overloaded_error`, rate limits, an
  aborted generation) are parsed into that field rather than skipped — they
  arrive inside an otherwise successful HTTP 200 stream. OpenAI Responses
  streams that end without `response.completed` are reported the same way.
  The agent reply loop now consumes `ChatResponse.Error`: it logs a warning
  and emits a `model_partial_response` custom event, while still keeping the
  partial content (a truncated reply is usually more useful than none).
  Mid-stream **failover** is still not implemented: `FallbackChatModel` fails
  over on stream setup errors only, so a truncated stream is reported, not
  retried.
- **Responses reasoning replay (#2426):** OpenAI Responses reasoning items
  (incl. `encrypted_content`) are preserved on `ThinkingBlock.Extra` and
  replayed as native input items; multi-tool-call and multi-tool-result
  turns now convert completely (previously only the first survived).
  The STREAMING path (the agent's default) emits blocks in the same order as
  the non-streaming one — reasoning, then text, then tool calls — because
  replay follows block order and text-first would replay a reasoning item
  with nothing after it. Tool calls keep the order the API produced them in
  (a map range would randomize it). An empty replayable reasoning item is
  skipped rather than sent as `{}`, and a turn whose blocks the API cannot
  carry is emitted as an explicit placeholder instead of vanishing.
- **Gemini schemas (#2437):** nullable type arrays (`["string","null"]`) are
  sanitized; multi-type arrays become `anyOf`; a multi-type array beside an
  existing `anyOf` is left for the API to reject rather than silently
  dropping constraints.
- **Tracing (#2450):** chat spans record `gen_ai.response.finish_reasons`
  from the real response, marshaled as JSON (a `StopReason` containing a quote
  used to produce an invalid attribute value). The three failure shapes stay
  distinguishable: a canceled context reports `interrupted`, a transport or
  handler failure reports `error`, and a partial reply reported via
  `ChatResponse.Error` (#2350) reports `incomplete`.
- **Context images (#2362):** `ContextConfig.MaxImageNum` replaces the oldest
  images with text reminders (URL-backed images keep a pointer) before token
  counting. The rewrite is copy-on-write: `a.state.Context` shares its `*Msg`
  pointers (and nested tool-result block lists) with snapshots handed out
  earlier under the lock and read afterwards, so mutating them in place raced
  with concurrent history reads, checkpoint saves and serialization.
- **Prompt text (#2513):** default agentic-memory instructions no longer
  carry the malformed `</search>` tag.
- **Permission target shell (#2366 residual):** `permission.Context.TargetShell`
  pins the shell assumed by checks; the orchestrator and agent derive
  `"posix"` per call when a non-local workspace backend executes commands,
  so host-based PowerShell pattern checks no longer misfire on containers.
- **Read cache backends (#2092):** optional `tool.BackendStatter` lets the
  cache validate freshness against the backend's own filesystem
  (`workspace.ToolBackend` implements it via POSIX stat, trying the GNU
  `stat -c %Y` and BSD/busybox `stat -f %m` forms, with a lexical jail check
  before the path reaches a shell); backend writes and edits invalidate cached
  copies. Read→Edit now works in workspaces.
  - The path spelled into that shell command must name the SAME file `ReadFile`
    read, and the correct spelling is backend-specific, so it is delegated
    through the new optional `workspace.ExecPathResolver`. Docker, Daytona and
    AppleContainer resolve to an absolute in-sandbox path (`docker exec` has no
    `-w`, so a relative path would resolve against the image WORKDIR); K8s, E2B,
    OpenSandbox and bubblewrap pass the caller-relative path through, and for
    bubblewrap an absolute `BasePath`-joined path would be actively wrong
    because its `BasePath` is a HOST path that the sandbox sees as `/`.
    Backends that do not implement the interface get the relative form, which is
    the historical behavior. A wrong spelling is not just a wasted exec: it
    supplies a freshness key for the wrong file and the cache can then serve
    stale content as fresh.
  - The backend read path actually consults the cache. A stat round-trip costs
    at most one exec per read: on a miss it is paid once to obtain the mtime the
    entry is cached with, on a hit once to validate it. It is never paid purely
    to build a key nobody checks, which is what the first cut did.
  - A backend that does not implement `BackendStatter` caches nothing: a host
    `os.Stat` of a workspace-relative path is meaningless, or worse, matches
    an unrelated host file.
  - `GetCache`/`GetCacheWithMtime` return a copy. `removeAt` shifts elements
    inside the shared backing array, and `Remove` (called by Write/Edit) made
    the previously returned internal pointer race under concurrent tool
    batches.
- **Read images (#2114):** the Read tool returns image files as base64
  DataBlocks (host and backend paths). PDF page rendering is not ported
  (needs a rasterizer dependency).
  - Every image response also carries a leading text placeholder
    (`[shot.png: image/png, 12345 bytes]`). The agent's tool pipeline is
    string-based; without the placeholder a DataBlock-only response was
    flattened to an EMPTY tool result and the model concluded the file was
    empty.
  - The agent keeps the non-text blocks: `ToolResultBlock.Output` becomes a
    `[]message.ContentBlock` when a tool returns them, and stays a plain
    string otherwise, so existing consumers are unaffected.
  - Native rendering depends on the provider. The OpenAI **Responses** path
    converts image results into `input_image` parts (#2389). Chat
    Completions, Anthropic, Gemini and DashScope format tool results as text
    and therefore see the placeholder, not the pixels — there is no
    `model_input_types` capability probe yet (upstream has one), so Read
    cannot refuse images for a model that cannot see them.
  - Images above `tool.MaxInlineImageBytes` (256 KB) are reported as text
    instead of inlined. The token estimator decodes base64 back to raw bytes
    (`len*3/4`) and divides the total by four, so an inlined image costs roughly
    `fileSize/4` tokens: 256 KB is ~64k, and a 1 MB screenshot would be ~250k and
    trigger an immediate compression. Token counting now includes images carried inside
    a tool result.
  - The image is also emitted as a `tool_result_data_delta` event between the
    text delta and `tool_result_end`, so a consumer that rebuilds a message
    purely from the event stream (`Msg.AppendEvent`: channel gateways, the
    console renderer, replay tapes) ends up with the same content as the agent's
    own context. An event that would violate the #2370 source invariant is
    skipped with a debug log rather than emitted invalid, and the block stays on
    `ToolResultBlock.Output` either way.
  - Event payloads are capped at `agent.maxEventInlineDataBytes`, measured on
    the BASE64 form: 64 KB of base64 is roughly 48 KB of raw image, since
    base64 inflates by 4/3. An 800x600 capture of dense text or a photograph
    exceeds that easily, while a flat-colour UI capture may not. Above
    the cap the event is dropped with a debug log and the image still reaches
    the model through `ToolResultBlock.Output`. The cap exists because
    event volume is NOT bounded elsewhere: `middleware.NewRunJSONL` serializes
    every event verbatim, and the flight recorder's tail is capped by COUNT
    (`tailCap = 50`) with no byte accounting — `approxEntryBytes` covers
    messages/tools/response/error but not events, and `WithRecordSizeLimit`
    summarizes record messages only. Without the cap, one reply reading a
    handful of screenshots would write megabytes of run log and a
    multi-megabyte crash dump. The trade-off: stream-only consumers do not see
    images whose base64 exceeds 64 KB (they see the text placeholder), which
    they could not have rendered anyway. If a future consumer genuinely needs
    the pixels, move the bound to the recorder/run-log side rather than raising
    this constant.
- **Argument repair (#2496):** tool-call arguments get schema-guided type
  coercion on every call (`jsonx.RepairWithSchema` / `CoerceToSchema`):
  quoted numbers, stringified booleans, lone values for arrays, stringified
  objects. Keys are never dropped; uncoercible values go to validation as-is.
  `CoerceToSchema` is copy-on-write and RETURNS the coerced map — it never
  rewrites the caller's map, nested maps or slices in place. Strings that
  parse to a non-finite float (`"NaN"`, `"Inf"`, `"1e999"`) are left alone so
  validation rejects them loudly instead of a later `json.Marshal` failing.
- **Error streaks (#1816):** `RepetitionBreakerMiddleware` gained an
  independent error dimension — the same call failing `WithRepetitionErrorThreshold`
  times injects an error hint; the next identical failure aborts with
  `ErrToolRepetition`. Error-state responses (nil Go error) now feed the
  error streak instead of counting as successes.
- **Compression accounting (#2433):** compression model calls accumulate
  usage (`GenerateStructuredOutputWithUsage`) and the reply loop emits it as
  a model-call-end event so budgets and cost tracking include it.
- **Forced finalization (#2443):** exhausting the react budget triggers one
  tools-disabled summary call (hint + `tool_choice: none`) so replies end
  with text instead of silence; finished reason stays `exceed_max_iters`.
  `tool_choice: none` is a request, not a guarantee — local and proxy-backed
  providers (Ollama, vLLM, assorted OpenAI-compatible gateways) ignore it
  routinely — so any tool calls in that reply are dropped before the context
  save. Stored unexecuted calls would be picked up by the NEXT reply's
  `checkNextAction` and run as ghost tool calls.
  As a side effect the `exceed_max_iters` event is no longer emitted on the
  last loop iteration when that iteration finished normally.
  - The extra call is unconditional and there is no flag to disable it. Every
    reply that exhausts `ReactConfig.MaxIters` costs one more model call over the
    full context, which at that point is the longest it will be. It is emitted as
    `model_call_start` and `model_call_end`, so budget and cost middleware account
    for it, but a workload that routinely hits `MaxIters` has a higher per-reply
    cost. Raise `MaxIters` or shorten the context if that matters.
- **RAG scores (#2486):** `rag.Document.Score` carries retrieval relevance,
  normalized higher-is-better (Milvus L2 negated); ES/Qdrant/MongoDB populate
  it; `RerankedIndex` carries rerank scores onto documents.
- **LLM rerank (#1975):** `rag.NewLLMReranker` implements `Reranker` over any
  `ChatModel` via structured output, with per-(query,doc) score caching.
  Document excerpts are truncated by RUNE (`WithLLMRerankerDocChars`) so a
  multi-byte character is never split, and the whole judge prompt is bounded
  by `WithLLMRerankerPromptRunes` (default 24000) by shrinking the per-document
  budget — candidates are never dropped, because a missing candidate would be
  scored 0 and silently sink in the ranking. Document text is interpolated into
  the judge prompt as-is, so adversarial corpus content can still try to
  influence scores (inherited from the upstream design).
- **Chunker config (#2083 core):** `ChunkConfig` gained an explicit `Unit`
  (chars / approx_tokens) and `Validate()`; API layers can reject bad configs
  instead of silent fallback. App/KB pipeline and WebUI surfaces are not
  ported (Go has no index worker/KB routes).
- **Agent-driven compression (#2143):** `tool.NewCompressContextTool` +
  `agent.WithAgentDrivenCompression()` register a `compress_context` tool the
  model can call itself.
  - The seam is `tool.CompressFunc`, returning a `tool.CompressionResult`.
    The tool reports honestly whether anything was actually summarized: below
    the threshold the reply says so, instead of claiming success and teaching
    the model that details it can no longer see are still in context.
  - The tool compresses at `ContextConfig.AgentDrivenTriggerRatio` (default
    `TriggerRatio/2`, clamped to at most `TriggerRatio`). Without a lower bar
    the automatic path always fires first and the model can never trigger it.
  - The tool is `ConcurrencySafe: false` (it rewrites the shared message
    history) and returns `permission.BehaviorAllow` so an ASK-mode permission
    engine does not stall every model-initiated compression.
  - The compression split never sweeps an unfinished tool call into the
    summarized portion, and never leaves a call on the opposite side from its
    own result (`pullSplitBackForToolPairs`, iterated to a fixpoint after
    `adjustSplitForToolPairs`). Both repairs move the split BACKWARD: pushing it
    forward — which is how an orphan result was repaired before — can drag an
    in-flight call into the summary and expose further split pairs. The
    `reserve_ratio=0` emergency fallback (context already over the window)
    still compresses everything; that trade-off is documented at the call site.
- **Native multimodal tool outputs (#2389):** Responses-API tool results
  carrying images become native `input_image`/`input_text` content parts
  instead of flattened text.

Recently landed (since initial hardening):

- ~~Full tool-in-sandbox execution.~~ **Done:** `workspace.ToolBackend` adapter
  (Workspace → `tool.Backend`); Bash, read, write, and edit all route through a
  configured backend using workspace-relative paths. Wire with
  `tool.WithBackend(ctx, workspace.NewToolBackend(ws))` for real Docker/E2B
  isolation; the rich local path (streaming/cwd/read-cache) is the default.
- ~~Prometheus exporter + `/metrics` + trace-context propagation~~ **Done:**
  `metrics/prometheus` provider; trace integration through middleware/hooks. The current `loop.Hook` methods
  do not accept `context.Context`; caller-context propagation is API-specific.
- ~~JSON-Schema input validation~~ **Done:** `tool.ValidateInput` with fuzz target.
- ~~Module `/v2` decision~~ **Done:** module path is now `/v2`.

- **USD/CNY cost tracking:** `WithMaxCostUSD` rejects subsequent calls after
  already-accounted cost reaches the threshold (`ErrBudgetExceeded`). It does
  not reserve or estimate the next call's cost; individual or concurrent calls
  may overshoot. Missing usage/prices prevent complete accounting.
  `WithExchangeRate("CNY", 7.2)` converts the tracked total for display.
- ~~Record/replay eval harness~~ **Done:** `replay.Scorer` interface with 5
  built-in scorers (ExactMatch, Contains, JSONField, TextContains, Composite),
  `EvalTape()` runner producing `EvalReport`, and `AssertTape(t, ...)` go-test
  helper for regression testing agent behavior against recorded tapes.
- ~~Anthropic prompt-caching write path~~ **Done:** `AnthropicConfig.PromptCaching`
  + `applyPromptCaching()` + cache token tracking in both streaming and
  non-streaming paths. (Needs live-API integration test.)
- ~~`exception`→`errors` migration (Phase 1)~~ **Done:** Tool error types
  (`ToolNotFoundError`, `ToolJSONDecodeError`, etc.) moved to `errors/`;
  `errors.AgentError` gained `AgentMsg`/`AgentMessage()` for LLM-facing messages;
  `exception` aliases were a transitional step; the package has since been deleted.
- ~~`SecretStr.UnmarshalJSON`~~ **Done:** `SecretStr` can now be populated from
  JSON config files; value is stored internally, never re-exposed via Marshal.

- ~~`RedisFullStorage`~~ **Done:** full `FullStorage` implementation over Redis,
  using the existing `RedisClient` interface (no hard dependency on go-redis).
  All 28 methods implemented: credentials, agents, sessions, schedules, messages,
  teams. Message ordering preserved via per-session index key.
- ~~`SecretStr` dual-field (Phase 2)~~ **Done:** all 8 model provider configs
  now carry `SecretAPIKey SecretStr` alongside deprecated `APIKey string`.
  Constructors use `ResolveAPIKey()` to prefer the secret field. TTS/embedding/
  workspace configs were added in a later adoption pass listed below.
- ~~`exception` package removal (Phase 2)~~ **Done:** all 4 importing packages
  (`agent`, `tool`, `tool/orchestrator`, `tool/orchestrator_test`) migrated to
  `errors/`. Zero imports of `exception` remain outside the alias package itself.
  The temporary alias layer was removed in the final deletion step below.
- ~~OTLP setup helper~~ **Done:** shipped as `examples/tracing_otlp/` with a
  documented wiring pattern. No OTel SDK dependency added to the library.

- ~~`exception` package deletion (final)~~ **Done:** package removed entirely.
  All code uses `errors/` directly.
- ~~`SecretStr` adoption in TTS/embedding/workspace/hub configs~~ **Done:** all 14
  remaining config structs gained `SecretAPIKey model.SecretStr` with
  `ResolveAPIKey()` in constructors. Full coverage across the entire framework.
- ~~Output guardrails~~ **Done:** `GuardrailMiddleware` with 3 actions
  (Block/Redact/Warn), rule-based content filtering on model responses. Built-in
  rules: KeywordBlock, KeywordRedact, MaxLength, Custom. Hooks into `OnModelCall`.

- ~~Phase 3 porting batch~~ **Done:** built-in hub sources
  (`hub.GitHubMCPRegistry`, `hub.ClawHub`); per-agent workspace skill
  partitions (`skill.Store`, `/api/workspace/skill` routes implemented);
  agentic memory (`memory.FileStore` + `memory.AgenticMemoryMiddleware` +
  `app.WorkspaceAgentFactory` hook); session↔workspace sharing with
  refcounts + read-only artifact endpoints (`/api/workspace/share`,
  `/api/workspace/{id}/list_dir|read_file`). Path jail hardened:
  `LocalWorkspace` containment is separator-aware and symlink-aware;
  `BubblewrapWorkspace` containment is separator-aware.
  All code batches passed evaluator adversarial review (no HIGH findings).

## Deliberately not ported (2026-09 sync batch)

Upstream PRs triaged in the Python 8/14–9/7 window and intentionally skipped.
Each entry states the blocker, not a priority.

| Upstream | Item | Why it is not here |
|---|---|---|
| #2428 | GoalPipeline | Bounded non-interactive execution is implemented in `pipeline`; streaming/HITL resume and persistent goals remain deferred. See [the guide](docs/goal-pipeline.md) |
| #2386 / #2379 | team enhancements | `team/` is leader/worker only; the enhancements assume Python's team event model |
| #2142 | full A2AAgent protocol | Needs an SDK decision first: hand-rolled types in `a2a/` versus depending on an A2A Go SDK |
| #1755 | workspace prewarm pool | Prerequisites missing: isolation policy, and a workspace storage/lifecycle contract |
| #2311 | MCP SSE transport | Streamable HTTP client landed via `mcp/streamablehttp` (#55), backed by the official go-sdk. The legacy (2024-11-05 HTTP+SSE) transport remains unported; `mcp.HttpClient`'s bare JSON-RPC POST (`mcp/http.go`) remains for simple servers |
| n/a | channel and app Phase E items | Frontend work, tracked separately |

Mid-stream failover is also absent: `FallbackChatModel` fails over on stream
setup errors only, so a truncated stream is reported (#2350) and not retried.

Nothing wires model capabilities into the tool layer, so `Read` cannot decline to
return an image to a model that cannot see it. The card data exists
(`ModelCard.InputTypes`, `ModelCard.SupportsImages()`), but the lookup path does
not: `model.ResolveContextSize` reaches a card through the optional `ModelNamer`
interface, which only `openaiResponseModel` and `FallbackChatModel` (by
delegation) implement. The other eight providers do not implement `ModelNamer`;
of those, only `OllamaChatModel` implements `ContextSizer`, reporting the
explicitly configured `OllamaConfig.ContextSize`. Wiring this means adding
`ModelName()` to those eight first. For `OllamaChatModel`, that would also let
`ResolveContextSize` report a card's maximum for an undeclared window, which is
not the server's `num_ctx`.

## Codex-alignment non-goals

The codex-parity work (conversation kernel, persistent shell, permission
hardening, plan/context tools, elicitation, pre-compression) deliberately
stops at three codex mechanisms. These are policy statements, not pending
work; revisit only with a concrete portability or contract argument.

| Codex mechanism | Why agentscope-go does not adopt it |
|---|---|
| OS-level command sandbox (seatbelt/Landlock) as a default | Revisited as an opt-in Experimental addition: `sandbox.SeatbeltSandbox` (macOS) and `sandbox.LandlockSandbox` with the `agentscope-landlock-exec` helper (Linux) confine individual commands, and `agent.WithSandboxPolicy` / `tool.CheckSandboxPolicy` enforce call-level policy. A library still cannot confine its own host process, and built-in tool execution is not yet routed through `Sandbox.Execute` (follow-up wiring), so whole-process syscall policy remains a deployment concern. The always-on layers are unchanged: the permission engine gates every tool call (conjunctive subcommand matching, persistent learned rules), `LocalWorkspace`/`BubblewrapWorkspace` provide path jails and container-grade isolation, and MCP subprocesses start with a minimal environment. Hosts needing whole-process kernel confinement should still run the agent inside a container or seatbelt wrapper. |
| Guardian (secondary-model action review) | A fixed guardian policy would hard-code model, prompt and UX choices that hosts legitimately differ on. Host policy remains optional. `OnActing` wraps execution; `OnCheckPermission` is wired only for fresh sequential non-external `ReplyStream`/Conversation calls with an engine. Buffered Reply, resume/recovery, external tools, concurrent-dispatch batches and loop/orchestrator permission paths are not covered. See [middleware coverage](docs/middleware.md#oncheckpermission). This hook wiring supplies no classifier policy or automatic approvals. |
| Blocking config-time hooks | Constructors are pure and panic only on programmer error (see "Construction contract"); `LoadProjectConfig` reads project instruction and settings files without executing anything. Running host commands at construction or config load would invert that contract and put unobservable side effects outside the permission engine. Lifecycle interception belongs to middleware, which runs inside the reply loop with event visibility. |

## Open hardening work

- **Unify the two price types.** `middleware.ModelPrice`
  (`InputPerMillion`/`OutputPerMillion`/`CacheReadPerM`/`CacheWritePerM`, used by
  `NewCostTrackerMiddleware`) and `model.Price`
  (`Input`/`Output`/`CacheRead`/`CacheWrite`, used by `NewCostTracking` and the
  `model.ResolvePrice` overlay) describe the same thing with different names, so
  the two cost middlewares cannot share one map and `docs/middleware.md` has to
  warn readers about it. Pick one and alias or migrate the other.

- Complete sandbox enforcement: route built-in tool execution through
  `Sandbox.Execute` (backend wiring), propagate policies into spawned
  subagents, and add network host allowlists and resource limits.
- Isolate nested session-state objects and provide an explicit restore lifecycle.
- Extend atomic persistence to the remaining direct-write paths.
- Define cost reservation/accounting if a strict monetary ceiling is required.

See [execution and session hardening](docs/adversarial-hardening.md) for the
changes and limits established by PRs #4 and #5. Historical completed entries
above describe individual features, not a claim that these open items are solved.
