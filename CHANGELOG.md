# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

Version sections below correspond to git tags from `v2.0.4` onward. `[v2.0.3]`
predates the tagging convention and has **no** tag, so it cannot be verified with
`git log` — treat it as historical narrative. Per-version details for tagged
releases can be verified with `git log <prev-tag>..<tag> --oneline`.

## [Unreleased]

### Added — Main Thread participants for background tasks only

- `thread.Descriptor.BackgroundOnly` keeps a participant out of the
  foreground: it runs assigned tasks, but no query, transfer or failover makes
  it the owner. The Coordinator enforces it, also when a router, a model or an
  older log names the participant. It is off by default, and existing
  participants behave as before (#337).
- **BREAKING (source)** — Positional `thread.Descriptor` literals need
  updating. Use keyed fields such as
  `thread.Descriptor{Name: "edge", Zone: thread.ZoneEdge}`. Existing keyed
  literals need no changes.

### Fixed — Queued workflow fan-out budget enforcement

- `workflow`: `budgetAgent.Reply` now checks `BudgetTracker.Exceeded()` after
  acquiring a `MaxConcurrency` slot and before calling `AddTurn` /
  `AcquireAgent`, so queued fan-out agents fail with `ErrBudgetExceeded` once
  `MaxTokens` or `MaxDuration` is reached or exceeded instead of bypassing
  the limit.

### Added — Durable local tool approvals

- `agent.WithDurableApprovals` and `ResumeInterrupt` let a host answer a
  saved approval by ID after a restart using `storage.NewInterruptFileSaver`.
  See [durable local approvals](docs/reply-recovery.md#durable-local-approvals).

### Fixed — MCP stdio JSON-RPC ID and notification handling

- `mcp.StdioClient` now omits `"id"` from the `notifications/initialized`
  handshake notification per JSON-RPC 2.0 §4.1 and the MCP lifecycle spec
  (previously serialized `"id":0`, causing strict MCP servers to reject it as a
  request and leave the session uninitialized).
- `mcp.StdioServer` now preserves arbitrary valid MCP request IDs (`0`,
  negative/large integers, and strings) instead of treating `"id":0` as a
  notification (which hung `@modelcontextprotocol/sdk` clients on `initialize`)
  or rejecting string IDs with `-32700 parse error`, emits `"id":null` on
  parse/invalid-request errors when no valid ID can be decoded, validates
  `"jsonrpc":"2.0"` and `tools/call` object params, and skips whitespace-only
  lines.

### Added — Embedded-JS workflows and model arena

- `workflow` embeds JS via goja (pure Go) with agent fan-out, a budget bridge,
  and durable step-memoized resume after restart (RFC #315, B5).
- `arena` runs multiple model candidates on one task and selects a winner via an
  injectable judge; a `WorktreeMerger` seam defers merge to the worktree service
  (RFC #315, B6).
- New dependency `github.com/dop251/goja` (MIT) for embedded JS.

### Fixed — Workflow/arena review fixes (PR #333)

- `workflow` resume now uses step-numbered checkpoints
  (`StepCheckpoint{Step, Func, Args, Result}`): replay matches step number and
  verifies function+args, host-level failures and cancellation are never
  checkpointed and retry on resume, an agent error is saved as an error value
  and the last saved errored step is re-invoked on resume so a transient failure
  can recover (earlier handled errors replay deterministically), cancellation
  cannot be swallowed by script `try/catch`, and
  runs persisted in the old raw-array format are rejected (PR-new package; no
  released format). Fan-out results are keyed by registered name in request
  order; `Budget.MaxConcurrency` waits for a free slot (cancellable);
  `UnifiedAgentAdapter` added.
- `arena.Candidate.Options` added: per-candidate `agent.AgentOption`s applied
  after arena-derived options.

### Fixed — Sub-agent thinking budget, tool discoverability, and StopAll admission

- `ForkSummary` sends `MaxTokens + Budget` when captured thinking has an explicit
  budget, so a thinking budget at/above the peer cap no longer rejects Claude
  pre-4.7 background summaries; the `MaxTokens` cap excludes an explicit thinking
  budget. The Enable-without-Budget default-budget cache-miss limitation is
  documented (RFC #315, A1/A2).
- The `Agent` spawn tool's unknown-tool error lists the registered tool names, and
  the description states a child gets no tools unless names are passed; a
  `loop.Loop` built from `LoopOptions()` now forwards the agent's thinking config.
- `StopAll` prevents admission while draining, so a queued executor is never
  started mid-shutdown; a spawn arriving during the drain runs once after StopAll.

### Added — Agent thinking passthrough and sub-agent spawn controls

- `ModelConfig.Thinking` forwards extended thinking / budget / reasoning effort /
  level to the model on every reply-loop call (previously only injectable via a
  host `ChatModel` decorator wrapping `Chat()`). `ThinkingConfig.Enable` is a
  `*bool`: nil preserves the provider default (an effort-only or level-only
  config sends no thinking toggle), true enables and false explicitly disables
  extended thinking; `Budget` applies only when `Enable` is explicitly true.
- The `Agent` spawn tool accepts an optional `max_iters` bound forwarded to the
  subagent's reasoning-acting loop, and `agent.AgentSpawner` adapts a
  `*UnifiedAgent` to `tool.Spawner` so the tool can launch subagents of a parent
  agent (RFC #315, A1/A2).
- `agent.AgentDefinition` and `LoadAgentDefinitions` load JSON subagent presets
  (persona prompt + iteration budget); the spawn tool's `agent` argument spawns a
  predefined definition by name, with explicit arguments overriding its defaults
  (RFC #315, A2).
- The spawn tool accepts `model` and `tools` name overrides resolved by
  `agent.AgentSpawner` (`ModelResolver` / `Tools` registry); unknown names error,
  and a named tool set replaces the toolkit (RFC #315, A2). **Breaking:**
  `tool.SpawnConfig` gains `Tools []string` and is no longer comparable with
  `==`; compare fields instead if you relied on struct equality.
- `runtime.NewPriorityAgentManager` adds opt-in bounded priority scheduling for
  background spawns (higher priority first, FIFO on ties) when the concurrency
  cap is saturated; `NewAgentManager` behavior is unchanged (RFC #315, A2).

### Fixed — Sub-agent spawn reliability and security (PR #321 review)

- `UnifiedAgent.Spawn` and the `AgentSpawner` tool adapter fail when the child
  reply ends in error, is interrupted, or its context is canceled or times out,
  instead of reporting an empty success. The partial result (output so far,
  token usage, events, finished reason) is returned alongside the error. An
  exhausted iteration budget is not an error: the forced max-iteration summary
  is kept and reported via the new `SpawnResult.FinishedReason` (agent and tool
  layers), surfaced as `finished_reason` in the spawn tool output.
- Spawned subagents inherit a snapshot of the parent's permission context
  (rules, mode, working directories), so a tool denied in the parent cannot run
  in a child that receives it via the spawn `tools` override. Children run
  unattended: an Ask/Passthrough decision is denied immediately instead of
  blocking until the spawn timeout or auto-running. A parent without a
  permission context spawns unchecked children, matching the parent's posture.
- Spawned subagents inherit the parent's `ModelConfig.Thinking` (deep copy).
- `ForkSummary` replays the captured thinking settings so a fork sends the same
  thinking options as the main request (prompt-cache parity). Pre-4.7 Claude
  still requires thinking budget < per-call `max_tokens`: a fork with
  `ForkRequest.MaxTokens` at or below the budget fails with the adapter's
  error; raise `MaxTokens` or leave it zero.
- Priority-queue admission honors `Steerable`: an admitted background waiter
  with `AgentConfig.Steerable` runs through the steerable executor, so
  `Steer`/`Interrupt` work and the agent keeps running after its first answer,
  and a finishing steerable agent admits queued waiters just like a one-shot
  agent (PR #321 review).

### Fixed — Team input estimate

- Before the first activation, `TeamParticipant.State` now counts every text
  block in tool results from the loaded state and queued updates. Previously
  only the first text block contributed to the input token estimate.

### Added — Sandbox policy wiring

- Opt-in `agent.WithSandboxPolicy` enforces a `sandbox.Policy` on the default
  reply path (shared `tool.CheckSandboxPolicy`), with macOS seatbelt and Linux
  landlock light backends. Host-level egress allow-listing is documented as not
  achievable by seatbelt/landlock alone (needs a proxy/netns) (RFC #315, A8).

### Fixed — Sandbox policy enforcement and review fixes (PR #333)

- **BREAKING (behavior)** `tool.CheckSandboxPolicy` now decides on the resolved
  tool instance via a capability declaration (`SandboxCapabilities` /
  `SandboxCapabilityDeclarer`) instead of matching tool names: undeclared tools
  (including external/MCP tools) fail closed under active restrictions, writes
  are detected from the call content (`CheckReadOnly`), `FSWorkspaceOnly`
  contains write targets, and `DenyPaths` are canonicalized on both sides
  (lexical + symlink-resolved). Orchestrator sandbox policy behavior changed
  with it: name-spoofed or undeclared tools no longer pass. The
  `CheckSandboxPolicy` signature changed (PR-new Experimental API; no released
  callers).
- **BREAKING (behavior)** `sandbox.NetMode` renumbered: `NetUnspecified = 0`
  (zero value), `NetDisabled = 1`. Landlock `Setup` fails closed when network
  confinement is requested below ABI 4, and `AutoSelect` is now fail-closed:
  it aborts on backend Create/Setup errors (bounded teardown) instead of
  falling back to the noop backend.
- Landlock FS confinement grants writes to essential device nodes (`/dev/null`,
  `/dev/zero`, `/dev/full`, `/dev/tty`); all light backends now kill the whole
  process group on timeout (shared `internal/procgroup`); `MaxProcesses` is
  documented as advisory (RLIMIT_NPROC is per-UID, not per-sandbox).
- `OrchestratorConfig.Sandbox` is stored but not yet wired into built-in tool
  execution — a documented follow-up, not shipped wiring; an additive
  `Orchestrator.Sandbox()` getter supports host-side wiring.

### Fixed — OpenSandbox command cancellation

- Canceling a foreground command now requests an interrupt for its execution
  ID when available. The workspace remains open for subsequent commands.

### Fixed — OpenSandbox command results and file uploads

- OpenSandbox workspaces now read unprefixed JSON command events from execd
  and send upload metadata as a JSON file part.

### Added — Per-image detail in OpenAI Chat Completions

- `message.DataBlock.Detail` survives message JSON round trips. The default
  `OpenAIChatModel` formatter sends it as `image_url.detail` for URL and base64
  images when set. Shared formatters leave it off by default (#334).
- **BREAKING (source)** — Positional `message.DataBlock` literals need updating.
  Use keyed fields such as `message.DataBlock{Type: "data", Source: src}`.
  Existing keyed literals and messages without `detail` need no changes.

### Fixed — Team worker dispatch, handler cancellation, and import symlink guards

- `team.RunWorkerLoop` revalidates each assignment against the board right
  before dispatch: stale snapshot entries are no longer dispatched once a task
  has been reassigned or completed elsewhere while an earlier handler ran.
  Execution remains at-least-once, not exactly-once: a handler already in
  flight when its task is reassigned can still run to completion under both
  assignees, and the board rejects the stale completion report.
- Worker-loop handlers receive a context canceled with cause `ErrMemberRemoved`
  or `ErrBoardClosed` when the member is removed, the team is disbanded, or the
  board closes, so `RemoveMember`/`Disband` stop in-flight handlers instead of
  only preventing future dispatches.
- `skill.ImportClaudePlugin` no longer follows symlinked `skills`, `commands`,
  or `.claude-plugin` directories out of the plugin: a symlinked or
  non-directory `skills`/`commands` folder is recorded as a `SkippedItem` while
  the other kind still imports, and a symlinked `.claude-plugin` manifest
  directory is a structural error. Behavior change: a regular file at
  `skills`/`commands` is now skipped (`SkippedItem`) instead of aborting the
  whole import.
- The hub installer now runs the `extension.json` manifest itself through the
  component-wise symlink guard and requires a regular file, so a symlinked
  manifest cannot read content from outside the clone. A missing manifest now
  reports `hub: stat extension path` (still wrapping `fs.ErrNotExist`).
- `skill.HeuristicSummarizer` truncates descriptions at a UTF-8 rune boundary
  instead of splitting a multibyte rune at byte 200.
- Extension uninstall and update (`hub.ExtensionInstaller.Remove`/`Update`)
  no longer delete a skill directory that was reused for a different skill:
  cleanup removes a recorded directory only while its current frontmatter
  name still matches the installation's registration, and fails closed when
  the partition cannot be listed. A personal skill added via
  `skill.Store.AddDir` under a removed bundled skill's basename survives
  uninstall (#332).

### Added — Plan mode, goal lifecycle, classifier-assisted permission, and working memory

- `permission` mode switching (`Engine.Mode`/`SetMode`/`CompareAndSwapMode`) and a
  `PlanMode` controller with `enter_plan_mode`/`exit_plan_mode` tools: plan mode
  enforces read-only and exits only through an approval ask (RFC #315, B9).
- `pipeline` goal lifecycle: token-budget bounding, pause/resume via a
  JSON-serializable `GoalCheckpoint`, and a completion audit on every terminal
  path (RFC #315, B4).
- `permission/auto` classifier-assisted decisions resolve only default fallback
  asks (allow/ask/deny bands) with input redaction, fail-closed to a human on any
  classifier error; deny/ask rules and safety asks are never auto-resolved
  (RFC #315, A11).
- `agent.WithWorkingMemory` extracts salient facts at compaction discard points
  and re-injects them after the summary (bounded, deduped, checkpointed)
  (RFC #315, B7).

### Fixed — LSP freshness for unopened files and server lifecycle

- The `LSP` tool accepts an optional `changedFiles` hint and sends
  `workspace/didChangeWatchedFiles`, so diagnostics/rename reflect edits to files
  the tool had not opened; the tool description also guides the model to run
  diagnostics on each edited/created file first (RFC #315, A7 follow-up).
- The language server is started with `context.WithoutCancel`, so it no longer
  dies when the starting call's context is cancelled; a dead/exited server is
  restarted on next use. `Close` (via type assertion) reaps the process; a host
  creating the tool per request must Close it to avoid leaking a server.

### Added — LSP diagnostics/code-actions/rename and MCP resources/prompts

- The `LSP` tool gains `diagnostics` (pull diagnostics), `codeActions`
  (quick-fixes / refactorings), and `rename` (returns the proposed WorkspaceEdit
  without applying it) operations; the `lsp` client adds `Diagnostics`,
  `CodeActions`, `Rename` and formatters (RFC #315, A7).
- MCP `StdioClient` and `HttpClient` gain `ListResources`, `ReadResource`,
  `ListPrompts`, and `GetPrompt` (resources/prompts primitives). The `Client`
  interface is unchanged, so existing implementations are not broken
  (RFC #315, A5).

### Fixed — LSP multi-workspace routing on Windows

- `LSP` workspace containment (`WithLSPWorkspaces` / `workspaceFor`) now falls
  back to `os.SameFile` identity when the lexical path check fails, so a file
  addressed through a Windows 8.3 short name, different case, or a
  symlink/junction alias still routes to the registered workspace instead of
  falling back to `rootDir`. Lexical (POSIX) routing is unchanged; the fallback
  only adds matches for genuinely identical directories (#325).

### Added — Session registry, file rewind, worktree service, and background-agent durability

- `session.NewRegistry` layers rename/archive/tags/label/search/export/import
  metadata and an index over the existing session KV store (bounded, opt-in)
  (RFC #315, A10).
- `workspace.NewFileHistory` keeps bounded pre-edit shadow snapshots;
  `durability.NewRewindCoordinator` binds a checkpoint to conversation + file
  state and `tool.RewindTool` restores both (RFC #315, B3).
- `workspace.NewWorktreeService` manages linked git worktrees
  (enter/exit/pin/exclude/merge-back), bounded and conflict-safe (RFC #315, B10).
- `runtime.NewPersistentAgentManager` persists managed agents and recovers them
  on startup; steerable background agents expose `Steer`/`Interrupt`, and
  `tool.BackgroundAgentTool` spawns/steers them from the tool layer
  (RFC #315, B12).

### Added — Memory management tools and repetition-input normalizer

- The memory middleware exposes `delete_memory`, `edit_memory`, and `list_memory`
  tools so an agent can curate its own memory, and `search_memory` shows each
  memory's ID. All five tools are bound to the configured user: delete/edit
  verify ownership against the user's memory list before mutating and reject
  other users' IDs; delete batches validate IDs up front and report already
  deleted / not-attempted targets when a batch fails mid-way. Editing uses the
  optional `MemoryUpdater` backend capability (InMemory, File, Mem0); backends
  without it report `ErrStoreUnsupported` (RFC #315, A16).
- `WithRepetitionNormalizer` rewrites a tool-call input before hashing so the
  repetition breaker catches spins that vary only in timestamps / UUIDs / random
  numbers; `NormalizeCommonVariables` is a ready-made normalizer. The callback
  runs outside the streak lock and must be safe for concurrent use (RFC #315,
  A17).
- Memory `Consolidate` ("dream") prunes stale entries and merges duplicates via
  an injectable summarizer (add-then-delete, bounded, dry-run), and opt-in async
  relevance retrieval ranks memory files through an injectable selector and
  injects a hint into the system prompt (RFC #315, A16).
- `WithRepetitionModelThresholds` / `WithRepetitionModelErrorThresholds` adapt the
  repetition threshold per model, and `WithRepetitionCrossReplyThreshold` detects
  identical-call patterns across replies (both opt-in, backward compatible)
  (RFC #315, A17).

### Fixed — Responses images with pointer sources

- **BREAKING (behavior)** The OpenAI Responses formatter sends supported
  images in value `DataBlock`s backed by `*message.URLSource` or
  `*message.Base64Source`. These images previously disappeared from messages
  and hints or became text placeholders in tool results. For text-only
  requests, remove the image blocks or replace them with text before sending.

### Fixed — streaming tool results

- `tool.CollectStream` now merges pointer and value fragments with the same
  nonempty ID within each block type. Merged text and base64 data blocks are
  returned as values without modifying the input chunks.

### Added — Team task board/orchestration, skill growth, and extension system

- `team.TaskBoard` (single-writer, snapshot reads) with leader/member task tools,
  a plan-approval gate, and leader/worker orchestration loops over the existing
  team messaging (RFC #315, A4). `team_task_list` shows each task's detail so
  members working through tools can read the leader's instructions.
- `skill.Distiller` (injectable summarizer) generates a skill from a session;
  `skill.Curator` audits/dedupes/prunes; `ImportClaudePlugin` imports claude
  skills/commands (RFC #315, A9).
- `hub` extension manifest (`extension.json`) bundling commands+hooks+MCP+skills
  with git install/update/remove (bounded v1; hook execution/MCP launch deferred)
  (RFC #315, B11). See `docs/design/extension-system.md`.

### Added — Behavior genome substrate

- Experimental `genome` package reifies agent behavior into a versioned,
  content-addressed `Genome` with fragment and manifest `Diff` and a `Parent`
  lineage link (`Seal`, `Validate`, `VerifyID`). `GenomeDiff` carries a manifest
  section (included in `Hash`) and a `ChangedKeys` helper; dependencies name the
  fragment they back, and the `manifest.` key prefix is reserved. This is the
  substrate for the self-evolving agent RFC (#306, item 1): reification and diff
  only — no evolution, flow-type checking, promotion gate, or memory evolution yet.

### Fixed — forced final summary tool schemas, fork capture, and tool-choice none

- `UnifiedAgent` now sends the active toolkit schemas alongside
  `ToolChoice: "none"` on its max-iterations forced final summary call and
  suppresses `WithForkCapture` recording for that fallback call, keeping the
  prompt prefix aligned with normal rounds and preventing subsequent
  `ForkSnapshot`/`ForkSummary` calls from inheriting `ToolChoice: "none"` or
  the ephemeral max-iterations reminder.
- `GeminiChatModel` now maps `model.ToolChoice` to Gemini
  `tool_config.function_calling_config` (`"none"` -> `"NONE"`, `"auto"` ->
  `"AUTO"`, `"required"` / named tool -> `"ANY"`), filters the declared
  functions by a `ToolChoice.Tools` whitelist in the default and `"auto"`
  modes, and `OllamaNativeChatModel` omits `tools` without logging a warning
  when `ToolChoice.Mode == "none"`. Gemini requests used to drop the tool
  choice, so the attempts of `model.GenerateStructuredOutput` that require a
  tool call now force it there too, and fall back to `"auto"` when Gemini
  rejects the forced call.

### Added — Daytona lease renewal on access

- Daytona workspaces can opt into lifetime management with `Lease`. Construction
  raises a shorter finite auto-stop interval and reads an optional TTL; operations
  extend that TTL when due only if the new deadline would be later. `Lease: 0`
  or `-1` leaves an attached sandbox provider-managed. Auto-pause workspaces,
  disabled auto-stop intervals and longer provider settings are left alone, and
  previous values are not restored. Confirmed renewal 404/410 returns
  `workspace.ErrLeaseLost`; no background heartbeat or `Close` is included. See
  [Daytona](docs/daytona.md).

### Added — Completed-reply checkpoint history

- Opt in to bounded in-memory checkpoint revisions and fork one into a fresh
  session. Forks retain conversation data without past grants, approvals, or
  runnable historical calls (#241, item 6).

### Fixed — Main Thread own-note scheduling and sequential peer-before-own forks

- `thread.Coordinator` now scales default `SummaryPolicy.OwnInit`
  (`max(10000, CompactAt/2)`) and `OwnEvery` (`max(5000, CompactAt/16)`) with
  the participant's reported compaction line, avoiding unused own-note forks
  on large-window cloud models. `OwnInit < 0`, which used to select the
  default, now disables own notes.
- When a fork job runs both a peer summary and own notes, `Coordinator` now
  finishes the peer summary (and unblocks waiting edge handovers) before
  starting own notes sequentially. `participant.TeamParticipant.Fork` runs on
  the master that took the snapshot, so notes that start after the next turn
  built a new master are still written and offered to it.

### Changed

- The `truncated_tool_batch_rejected` event now reports `value.calls` (discarded
  call IDs and names in response order) and `value.count` instead of a null
  value. The event excludes tool arguments and results (#304).

### Fixed — Daytona workspace API compatibility

- Replace the obsolete `/workspace/...` routes with the current Daytona
  lifecycle `GET /sandbox/{idOrName}` lookup and the sandbox's toolbox proxy
  routes for command execution and file operations. Command output is read from
  the toolbox `result` field; `CommandTimeout` is also sent as the process
  timeout. See [Daytona](docs/daytona.md).
### Added — Genome provenance store

- Experimental `genome.ProvenanceStore` (memory + JSON Lines file) records
  append-only lifecycle events (capture/derive/express/rollback/diff) with
  idempotent dedup (a reused key for a different event conflicts), a genome-owned
  environment epoch, a log schema version, and optional signatures. Entries carry
  `ParentSeq`, an entry-level parent link required on derive/rollback, so
  `Lineage(ctx, store, seq)` walks the exact history (a revert keeps its full
  chain) and `Blame(ctx, store, seq, key)` attributes a fragment within one
  revision's chain; an unknown start seq is an error. The file store is
  single-writer: Open holds an exclusive lock on a separate <log>.lock file
  (ErrProvenanceLocked), a read-only open skips truncation for concurrent
  Lineage/Blame, and a stale-write guard (size + os.SameFile) backs it up. Replay
  validates the schema version and parent ordering (#306, item 1).

### Changed — Main Thread promoted to Stable

- Promoted `pkg/agentscope/thread`, `pkg/agentscope/thread/participant`,
  `pkg/agentscope/thread/route` and the opt-in `agent` thread seams from
  Experimental to Stable in `STABILITY.md`, added the three `thread` packages
  to `.github/scripts/api-compat.sh`, and recorded the live evaluations of the
  library in `docs/design/main-thread.md` and `docs/main-thread.md`: four with
  the host switching sides, the latest on new tasks, and two with the transfer,
  assign and report tools on, which showed no lead. The schemas, prompts and
  default installation of those three tools stay Experimental; their Go API is
  Stable. `STABILITY.md` lists what the evaluations do not show. Types from
  packages that are not Stable keep their own tier (#326).

## [v2.0.13] - 2026-12-21

### Added — Pipeline barrier

- `pipeline.RunBarrier` joins required branches and folds updates in declaration
  order, with per-branch diagnostics and an explicit commit result (#241, item 5).

### Added — E2B lease renewal on access

- E2B workspaces now create with a 30-minute lease and renew before operations
  when due. `Lease: -1` preserves unmanaged provider lifetime; `Timeout` keeps
  its HTTP meaning. The new default can increase runtime and cost.
- Renewal scheduling is shared internally for future provider adapters. Confirmed
  expiry returns `workspace.ErrLeaseLost`, including through `FileExists`.
  No heartbeat or mid-command renewal is included. See [E2B](docs/e2b.md).

### Added — OpenSandbox lease renewal on access

- OpenSandbox workspaces now create with a 30-minute lease (sent as `timeout`)
  and renew before operations via `POST /sandboxes/{id}/renew-expiration`.
  `Lease: -1` omits the creation timeout; attached `SandboxID` workspaces stay
  unmanaged and reject a positive lease. Created sandboxes now live 30 minutes
  by default instead of 10, which can increase runtime and cost. See
  [OpenSandbox](docs/opensandbox.md).

### Changed — Windows sensitive-path checks

- Sensitive-path checks on Windows now account for case, Win32 trailing dots
  and spaces, alternate data streams, and resolvable short names. Ambiguous
  device paths, UNC paths or unresolved short names require confirmation. This does not
  resolve symlinks or junctions or prevent filesystem races.

### Fixed — E2B lifecycle and envd protocol compatibility

- Migrate sandbox creation to `api.e2b.app/v2/sandboxes` with `X-API-Key`.
  Move file and command operations to sandbox-scoped envd, including signed
  binary file transfer and Connect JSON filesystem/process RPCs.
- Preserve nonzero command exits; reject incomplete or malformed responses and
  attempt bounded cleanup of known unfinished processes. `Timeout` remains an
  HTTP timeout; lease configuration is separate. Templates now need
  envd >= 0.3.0. See [E2B configuration and limits](docs/e2b.md).

### Added — typed streaming user messages

- `UnifiedAgent.ReplyStreamMessage` starts a native streamed reply with text
  and data blocks, including data-only messages. It uses the same thread cursor
  and recovery checkpoints as `ReplyStream`.

### Fixed — OpenSandbox upstream API compatibility

- Replace the custom gateway protocol with lifecycle authentication, native
  image/template creation, execd endpoint discovery, binary file transfer and
  SSE command results. Go 1.25 remains supported with no new dependency.
- **Behavior change:** creation now requires `Image` or a native `Template`
  (`templateId`); implicit `default` templates and the custom gateway protocol
  are no longer supported. Bare host URLs use `/v1`. Created sandboxes have a
  600-second timeout without renewal. Relative files and commands share the
  configurable `WorkDir`. See [migration details](docs/opensandbox.md).

### Security — dependency bumps

- Upgrade Echo v4 to v4.16.3, gRPC to v1.83.2, quic-go to v0.59.1 and the
  OpenTelemetry API and trace modules to v1.47.0. These updates address
  both reachable vulnerabilities and additional advisories that
  `govulncheck` flagged only at the package or module level.
- **BREAKING (build requirement)** Raise the Go minimum from 1.25.0 to
  1.26.12 and upgrade `golang.org/x/net` to v0.64.0 for the standard-library
  and HTTP/2 fixes tracked in #170 (Scorecard alert #28). Update local and
  CI toolchains and rebuild binaries. On Go 1.27 use 1.27.5 or later.
  The security workflow now fails on reachable findings in `./pkg/...`.

- Add opt-in input-policy detection for DeepSeek, Moonshot, MiniMax, DashScope,
  OpenAI Responses, and Gemini prompt feedback, preserving original error codes
  and HTTP causes. Responses safety codes retain unknown phase and explicit
  review requirements.

### Fixed — length-truncated tool batches

- Buffered agent and loop responses stopped by the output limit no longer
  execute or persist partial tool-call batches. Partial text remains available,
  and a `truncated_tool_batch_rejected` event identifies the discarded batch.

### Added — strict sandbox provider selection

- Add `sandbox.AutoSelectStrict` to select only explicitly named registered
  sandbox providers, with a five-second cleanup context and stage-only failure
  diagnostics. Providers that ignore the cleanup context can still block.
  Existing `AutoSelect` behavior is unchanged.

### Changed — AgentScope Studio web UI refactor

- Rebuilt the embedded Studio frontend as native ES modules (no build step) with
  a reactive store and per-message views that own their DOM, fixing the
  session-switch / concurrent-stream cross-wiring bug class. Streaming appends
  text incrementally and renders Markdown once per block, preserving selection
  and scroll position.
- New spectral brand design system (AgentScope cyan→blue→violet), embedded Inter
  and Space Grotesk fonts, editorial welcome with a live agent-loop preview,
  elevated answer containers, code blocks with language tags and copy buttons,
  and collapsible thinking / tool / result cards.
- Accessibility: proper list/dialog/alertdialog roles, dialog focus trap and
  restore, `role=log` transcript with a separate polite status, AA contrast,
  skip link, keyboard support and reduced-motion handling.
- Frontend unit tests (`node --test` with a dependency-free dev-only DOM shim,
  `tests/dom-shim.js`; no `npm install`) run in a new `webui-frontend` CI job. The shipped UI remains dependency-free with no build
  step; see `docs/webui.md`.

### Fixed — Bash, Glob and Grep use the configured workspace (#279)

- Streaming Bash now runs through the configured backend and returns one
  final chunk. Background jobs retain the backend and sandbox policy.
- Glob and Grep search the workspace and report unsupported operations
  explicitly. See [workspace backend support](docs/tools.md#workspace-backend-support).

### Fixed — Kubernetes workspace cleanup (#289)

- `K8sWorkspace.Close` now deletes only the Pod and PVC that the workspace
  created. It preserves reused resources and checks each UID before deletion
  to protect replacements with the same name. Callers that relied on `Close`
  to remove pre-existing resources must now manage their cleanup separately.
- Failed setup rolls back newly created resources. Cleanup errors are reported
  alongside the original setup error, and `Close` reports failed deletions.

### Fixed — loop rejects non-positive MaxIters

- `loop.Loop` now fails fast with a clear error when `MaxIters` is zero or
  negative, instead of silently ending the reply before any reasoning step
  (`WithMaxIters`). Positive values are unaffected.

### Fixed — media-type matching ignores case and parameters

- Media-type matching is now case- and parameter-insensitive:
  `formatter.SupportsMediaType` and the image/* / audio/* prefix checks
  normalize candidates via the new `message.NormalizeMediaType`, accepting
  variants such as `Image/PNG` or `image/png; charset=binary`.
  `DataBlock.GetMediaType`, wire output and event round-trips keep the raw
  media type.

### Fixed — Gemini schema sanitizer inlines local $ref

- `SanitizeSchemaForGemini` now resolves local `#/...` `$ref` pointers (into
  `$defs`/`definitions`) before stripping unsupported keywords, so referenced
  subschemas are preserved instead of dropped. Cyclic references terminate via
  a path-scoped visited set (the cyclic `$ref` is left for stripping) and
  deep-copied merges; unresolvable pointers are still stripped.

### Fixed — read-only command classification inspects write/execute flags

- `tool.IsReadOnlyCommand` no longer classifies `rg --pre …` (runs a
  preprocessor) or `tree -o …` / `--output=…` (writes a file) as read-only, so
  they are not auto-allowed. Plain `rg` / `tree` usage is unaffected.

### Fixed — PowerShell preserves native exit codes

- `platform.Shell.DeriveExecArgs` appends an exit-status guard for PowerShell so
  a failing trailing native command keeps its own exit code (previously reported
  as 1) and a stale `$LASTEXITCODE` no longer overrides a succeeding final
  statement. A directly written failing last statement already exited non-zero.
  Residual limitations: a scriptblock-wrapped failure (`& { ... }`) still exits 0,
  and a failing cmdlet after an earlier native command failure inherits the stale
  native exit code (non-zero, but not necessarily 1). Bash/zsh/sh/cmd are unchanged.

### Added — Volcengine input policy errors

- Set `VolcengineConfig.RaiseOnContentPolicy` to receive a typed
  `ContentPolicyError` for explicit Ark input text and image blocks in
  `Chat` and during `ChatStream` setup. The option defaults to false.

### Fixed — Reranker prompt size

- `LLMReranker` now includes the full prompt header, candidate labels, line
  breaks and ellipses in `WithLLMRerankerPromptRunes`. If the minimum prompt
  cannot fit, it returns an error before calling the model.

### Fixed — Redis message history

- `RedisFullStorage` uses atomic updates for the ordered JSON message index
  when the injected client implements `RedisAtomicUpdater`. Legacy clients
  retain per-instance locking (#239, item 14).

### Fixed — MCP tool results

- Preserve embedded resource text, blobs and audio in tool results across the
  stdio, bare HTTP and Streamable HTTP clients.

### Added — Zhipu (GLM) Chat Completions adapter

- `model.NewZhipuChatModel` targets the BigModel OpenAI-compatible endpoint with
  GLM request rules: the thinking toggle applies to GLM-4.5 and newer, GLM-5.3/5.4
  reject disabling it, `reasoning_effort` is forwarded from GLM-5.2, and
  `tool_choice` is downgraded to `auto` (with `ToolChoice.Tools` filtering)
  because GLM accepts no other mode. `reasoning_content` becomes thinking blocks
  and the `sensitive` finish reason normalizes to `content_filter`.
- Four `zhipu` model cards (`glm-4.6`, `glm-5.2`, `glm-5.3`, `glm-5.4`) join the
  embedded catalog alongside the existing DashScope GLM cards. App/credential
  registration for `zhipu` is not part of this change.

### Added — local workspace snapshots

- Local workspaces can capture, compare and restore selected files through the optional `Snapshotter` interface (#241, item 1).

### Fixed — Studio session switching

- Returning to a previously visited session clears the previous session's
  messages from the chat pane. Reselecting the active session keeps its messages.

### Fixed — PDF page citations

- PDF retrieval chunks are created per physical page and carry a one-based page
  number. ReAct includes the page in retrieved context; older indexes remain
  readable and must be rebuilt to add page numbers.

### Added

- `agent.WithLengthContinuation` lets `UnifiedAgent` continue a length-limited
  OpenAI Chat Completions text stream once within a shared output budget.
  See [agent streaming](docs/streaming.md#one-time-text-continuation).

### Fixed — queued conversation compaction

- When `WithReplyRecovery` is enabled, a failed checkpoint of steered input
  returns its error to `Conversation.Compact` callers in the same batch
  instead of leaving them waiting after the turn ends.
### Fixed — PowerShell CLIXML output

- On Windows, Bash and persistent shell output decode recognized PowerShell
  CLIXML records into readable text. Incomplete or unrecognized envelopes
  remain in their captured form.

### Fixed — Windows shell read-only classification

- Windows command classification no longer automatically treats dynamic
  PowerShell syntax, redirections, or potentially writing command variants as
  read-only. Some previously auto-allowed commands now follow normal permission
  handling, including PowerShell script blocks and external CMD commands.

### Fixed — Anthropic thinking on Claude 4.7 and later

- `AnthropicChatModel` sends adaptive thinking with summarized display for
  Claude 4.7+ model IDs, which reject `thinking.type: "enabled"` with
  `budget_tokens`. Claude 4.6 and earlier keep the manual budget.

### Fixed — OpenAI-compatible refusal text

- Chat Completions responses preserve non-empty refusal text in buffered and
  streamed output and mark it in `ChatResponse.Metadata`, while keeping the
  provider's finish reason.

### Added — classifier model selection

- `bailian.Client.WithModel` and `openai.Client.WithModel` select a model for ordinary classification while
  retaining the client's configured model and managed target (#138, item 19).

### Fixed — content policy handling

- Agents and fallback chains honor typed content-policy errors before accepting
  buffered replies. Partial-output and review-required blocks prevent automatic
  retries and failover; established streams never replay a blocked response.
  Compression and structured-output helpers preserve the error, and the OpenAI
  server reports `400 content_filter`. Provider detection remains opt-in.

### Fixed — Excel column alignment

- `ExcelParser` now keeps values under their original columns when a worksheet
  omits empty cells. Reindex affected workbooks to update existing chunks.

### Fixed — inline text in Excel workbooks

- `ExcelParser` now reads plain and rich inline strings from the first worksheet.
  Previously, it dropped those cells' text and could return no documents for
  a sheet containing only inline strings.

### Fixed — file memory append boundaries

- `FileStore` keeps a successful memory append readable after reopening a
  file whose last JSON record has no newline, including a torn record left
  by an interrupted write. Reads still leave the backing file unchanged.

### Fixed

- Studio keeps earlier replies visible when a later message in the same
  session receives a streamed reply or ends without a response.
- Gemini TTS now defaults to `gemini-3.8-flash-tts` (replacing deprecated `gemini-2.5-flash-preview-tts`, scheduled for shutdown on 2026-12-18) and omits the unsupported `speaking_rate` field from `voice_config` in `generateContent` requests.
- Bash output truncated by a custom backend's configured tool output limit
  now starts with a notice giving the original combined stdout/stderr byte count.
- Improve Gemini tool schema compatibility for unsupported validation keywords,
  positional tuple items, and object-based unions.
- Studio clears the typing indicator and blinking cursor when you press Stop,
  keeping any partial reply visible.

### Fixed — Main Thread: a participant prompt that leaves out `transfer`

- `participant.SystemPromptSection` always told the participant to hand the
  conversation over with `transfer`, including when the host's
  `PrepareOptions.Tools` left that tool out. The new
  `PrepareOptions.SystemPromptSection` method renders the same section for a
  participant prepared with those options (by `Prepare` or
  `TeamConfig.Prepare`) and drops the line when `transfer` is not installed.
  With the default tools it returns the package section unchanged, and the
  package function keeps its output.

### Changed — Main Thread: every edge handover resets to the peer summary

- An edge handover (the edge running after another participant held the
  foreground) now resets the edge to the newest peer summary written for it
  whenever one exists, and imports every entry the summary does not cover,
  the edge's own included. Before, it reset only when that summary covered
  entries past the edge's last activity and was not the one its last clear
  applied, and otherwise imported incrementally on top of the edge's old
  context. That happened after every cloud segment too short to refresh the
  summary.
- The handover first waits for a peer summary still being written for the
  edge: the one a `Transfer` to the edge calls for, or one a cloud reply that
  just ended started. It waits at most `ImportPolicy.SummaryWait` (new;
  default 2 minutes, negative for no wait; a failover does not wait), so a
  Transfer's edge no longer starts from an older summary. A summary that
  lands after the handover's trigger is used when it covers nothing past it.
- A reset that outgrows `SummaryPolicy.PeerRatio` of the edge's window (no
  refreshed summary came) is applied with what fits, and the rest follows as
  the chunked import with compactions. Before, a reset had no budget and was
  left to the agent's own compression. With no summary written yet, a
  handover still imports incrementally.

### Changed — new input closes unanswered tool calls

- **BREAKING (behavior)** A reply with new input now closes this agent's
  tool calls that an earlier reply left without a result, instead of asking
  about them again. Migration:
  - To continue such calls after a restart, enable `WithReplyRecovery` and
    continue the reply with `ResumeReplyStream` before sending new input; it
    asks again under the checkpoint's reply ID. The option needs a
    `StateSaver`, a failed save ends the reply, and concurrent replies are
    rejected (see `docs/reply-recovery.md`).
  - `ResumeReplyStream` needs the recovery snapshot that only a reply run with
    `WithReplyRecovery` saves. A checkpoint without one (any v2.0.11
    checkpoint, and a v2.0.12 checkpoint written without the option) cannot be
    resumed: the next reply with input closes its parked calls, and the model
    can make them again.
  - When the reply closes a call, answers still queued for earlier requests
    are dropped: a confirmation or external result sent between replies (as
    `SubmitUserConfirmContext` and `SubmitExternalResultContext` allow) does
    not answer the next reply's calls. A host resends nothing for a closed
    call; the model asks again if it still needs it.
  - A v2.0.12 recovery checkpoint saved at the start of a reply that a plain
    restore continued holds the call before the input. `ResumeReplyStream`
    continues it as v2.0.12 did: a call that awaited approval reaches the
    model without a result, and a submitted call is requested again, with its
    result recorded after the input. A history that already holds a result
    after an input keeps that layout.
- What changed (#207): in v2.0.12 and earlier, the first reply with new input
  after a plain restore (`WithState`, then `Reply`, `ReplyStream` or a
  `Conversation` turn) asked again about calls awaiting approval or an
  external result, and recorded each result after the input. Anthropic
  documents that no message may come between a tool use and its result, and
  the layout misled compression (kept together since v2.0.12). Such calls come
  from a checkpoint saved while a reply waited for an approval or an external
  result; a thread participant activated with its agent restored hits the
  same path.
- A call is closed when no message holds a result for it and its state is not
  finished, so results a host stores in messages of their own (as
  `openaiserver` does) still answer their calls. Nothing runs and nothing is
  asked. Each closed call gets a result with state `interrupted` in its
  call's message, before the input, which tells the model:
  - a call that awaited approval did not run and was not refused;
  - a submitted external call may have run on the host, or may still be
    running, and a result the host returns now is not recorded (a late result
    naming the earlier reply is dropped; one with an empty `ReplyID` matches
    by call ID, as any late answer does);
  - a pending or allowed call cut off mid-step may or may not have taken
    effect. Before, the next reply sent such a call to the model with no
    result.
- The texts follow the restored state. A reply blocked on an approval saves
  nothing while it waits, so a call is restored as awaiting approval only
  from a state saved during the wait, by the host or by an overlapping reply.
  If the user approved it and the tool started before the process stopped,
  the call's result tells the model it did not run; a save after delivering
  the answer narrows that window, but cannot be ordered before the tool
  starts.
- Before its first model call the reply emits one custom event,
  `agent.ToolCallsInterruptedEvent` (`tool_calls_interrupted`), listing each
  closed call's ID, name, input, previous state and result text. It emits no
  tool events for them, so a thread participant does not count them as calls
  of its activation.
- Also part of this break, rules from v2.0.12 that change:
  - "Host answers matched by reply ID": no reply asks again after a plain
    restore, so the rule that such a call also accepts the checkpoint's reply
    ID is removed. `ResumeReplyStream` keeps the checkpoint's reply ID, so an
    answer to the request seen before the restart still reaches the call.
  - "Loop hooks around resumed tool calls": the hooks run around the submitted
    calls `ResumeReplyStream` requests again, and no longer around calls a
    plain restore asked about again.
  - "Thread participant confirmation answers": a participant's confirmation
    request shown before a restart is void. `SubmitUserConfirm` refuses an
    answer to it that names the reply before the restart, and the owner asks
    again in a new request if it still needs the call.
- While another reply core of the agent has not returned (a canceled reply
  whose tool ignores cancellation), the reply closes and drops nothing, and
  overlapping replies stay unsafe as before: that core's results land after
  the new input, and a submitted call it waits for is requested again. A call
  that core awaits approval for is no longer asked about a second time; the
  new reply ends with the waiting message.

- Add opt-in output content-policy classification for OpenAI Chat, Anthropic and
  Gemini. Check `ChatResponse.Error` for `*model.ContentPolicyError`; the agent
  retry/failover policy and input-side provider mapping remain future work.

### Fixed — Qdrant text indexing

- `QdrantTextIndex.AddDocuments` keeps each document's text and vector with
  its ID when several documents share metadata. It also leaves the caller's
  metadata unchanged.

### Fixed — PowerPoint slide references

- `PPTParser` now follows the presentation order for text, slide numbers
  and document IDs after slides are moved. Rebuild affected indexes to
  replace entries that used slide filenames for numbering.

## [v2.0.12] - 2026-11-26

### Fixed — turn statistics data race

- The `turn_stats` event copies the reply's statistics under the agent's lock
  before reading them. A reply started while a canceled reply's tool was
  still running shares the statistics with that reply's core, which records
  into them under the lock; the race detector reported the unlocked read.
  The two replies' counts still mix in that case.

### Fixed — thread participant confirmation answers

- `participant.AgentParticipant.SubmitUserConfirm` refuses an answer that
  belongs to no pending confirmation request of the running activation: it
  must name the request's reply ID (or none, as the agent then matches by
  tool-call ID) and answer only that request's tool calls. Before, any answer
  counted as the answer to a pending request, and the agent dropped one that
  named another reply, such as a late answer to an interrupted activation's
  request: the request's own answer then failed with "no confirmation is
  pending" and the activation waited until it was interrupted. An answer
  naming the reply ID of a checkpoint whose call was asked again after a
  restart is refused too; answer the re-asked request.

### Fixed — compression keeping no message

- When the messages that fit the reserve hold a tool result whose call is in
  an earlier message, compression keeps them and the messages from the
  call's message on. It used to summarize that result and every message
  before it, and kept no message at all when the result was in the last one
  (#207). A reply produces this layout when a checkpoint saved while it
  waited for an approval or an external result is restored with `WithState`
  and continued with new input (`Reply`, `ReplyStream`, or a thread
  participant's next activation): it asks for the call again and records the
  result after the input, and its later rounds join the result's message, so
  that message stays last until the next input. A host-built history can
  hold it too. This applies to the automatic trigger, `Compact`,
  `CompactStrict`, the compaction of context-overflow recovery and
  background precompression under the default `reserve_tail` strategy,
  without `WithContentBlockCompaction`, whose splitter is unchanged. As for a
  call still in flight, the kept messages can exceed the reserve, and with a
  large call message the trigger or the window; context-overflow recovery
  can then spend one more of its attempts and summary calls before it
  summarizes the call's message. The old result stands when the call is in
  the first message, when a kept result would answer no call before it
  among the kept messages (its call is gone, or call IDs repeat), and under
  `fresh_window`.
- Background precompression makes no result from a split that keeps no
  message. Applied at the trigger, such a result dropped, without summarizing
  them, the rounds a reply had added to the snapshot's last message; the
  trigger now compresses synchronously instead.

### Fixed — file-tool workspace jail confinement

- `view_text_file`, `Glob`, and `LSP` now resolve paths through the workspace
  jail (`resolvePath`), so they honor `WithWorkspaceRoot` like the other file
  tools instead of bypassing it. `Glob` also filters matches to the base
  directory (symlink-aware), so a traversing pattern or an inner symlink cannot
  list paths outside it.

### Fixed — container workspace shell quoting

- Docker and Apple container file operations now single-quote paths with
  `shellQuote` instead of `%q`. Go's `%q` escapes double quotes and backslashes but leaves `$` and backtick
  command substitution active inside shell double quotes, so a path containing
  such metacharacters could trigger command substitution inside the container;
  single-quoting neutralizes them.

### Fixed — hub installer ID validation

- `SkillHub.Install` and `MCPHub.Install` now validate the card ID against a
  safe directory-name charset (the guard `ClawHub` uses). The charset excludes
  path separators and rejects `.`/`..`, so the ID is a single safe path
  component and a traversing ID can no longer write outside the target
  directory.

### Fixed — bubblewrap workspace symlink confinement

- `BubblewrapWorkspace.resolve` now resolves symlinks and re-checks containment,
  mirroring `LocalWorkspace`. Because bubblewrap file operations run host-side,
  a symlink planted inside the root (including a dangling link whose target
  does not yet exist) could previously redirect host-side reads and writes
  outside it; such paths now return `ErrPathEscape`.

### Fixed — MCP

- `StdioClient.ListTools`, `HttpClient.ListTools`, `streamablehttp.Client.ListTools`
  and `NewMCPToolkit` sort tool schemas by tool name so MCP tool lists remain
  deterministic across calls while `MergeToolkits` preserves toolkit order
  (#138, item 25; Python [#4090](https://github.com/agentscope-ai/agentscope/pull/4090)).

### Fixed — Gemini tool history

- Buffered and streamed Gemini requests preserve the text, tool calls, and
  tool-call thought signatures in agent replies that contain tool results (#208).

### Added — Jev model selection

- Jev supports an explicit model override for ordinary classification without
  changing the client's configured model or managed dispatch target (#138, item 19).

### Added — canonical replay of a local model's tool calls (experimental)

- `model.WithCanonicalReplay()` makes a `ConnectivityAwareModel` send the
  cloud the arguments of the local model's tool calls as compact JSON with
  sorted keys; `FallbackChatModel.CanonicalReplay` does the same for the calls
  of models later in the chain. The calls are marked in `ToolCallBlock.Extra`
  (`agentscope_writer_rank`) as they pass through and rewritten only in the
  copy of the history sent to a more preferred model: stored messages, the
  local model's requests and each model's own calls are unchanged. Both are
  off by default. In a replay of 11 recorded requests holding a local
  model's `write_file` calls, `gpt-6-luna` ran into an 8,000-token cap on 21
  to 27 of 330 replies per pass, all where the local model wrote `path`
  first, and on none with the keys sorted; sent through this code, on 20 of
  330 with the option off and none with it on. Only that tool and that pair
  of models were measured, on buffered `Chat` calls. See
  [canonical replay](docs/edge-deployment.md#replaying-the-local-models-tool-calls-experimental).

### Fixed — Ollama structured output

- Native Ollama now includes the thinking-disabled attempt in the structured
  output fallback sequence.

### Fixed — scheduler cancellation

- `InMemoryScheduler` preserves the canceled status when a running callback
  returns and skips callbacks for tasks canceled before they start.

### Fixed — Gemini tool result IDs

- Gemini adapter and formatter now carry nonempty tool-result IDs in
  `functionResponse.id` (#138, item 22). Provider-issued `functionCall.id`
  is preserved; calls and results echo the same ID, using the existing
  generated ID when the provider omits one.

### Fixed — explicit DeepSeek and Moonshot thinking

- Honor `WithThinking(true, 0)` in DeepSeek and non-K3 Moonshot buffered and
  streamed calls. Explicit enable now sends `thinking.type = "enabled"`
  instead of omitting the option.

### Fixed — Responses foreign tool-call IDs

- The Responses adapter and public formatter now omit a function-call item's
  optional `id` when the tool ID does not start with `fc`, preserving `call_id`
  for result correlation. This avoids invalid item IDs when replaying tool
  histories from other providers; existing `fc` item IDs remain unchanged.

### Fixed — workspace session ID validation

- `WorkspaceManager.GetOrCreate` now rejects session IDs that are empty, start
  with a dot, or contain path separators, mirroring `Share`; the workspace
  skill route maps an invalid ID to 400 instead of 500. This closes a path
  traversal where a crafted `session_id` could create a workspace outside the
  configured base directory.

### Fixed — DashScope TTS stream failures

- DashScope realtime `SynthesizeStream` now emits a terminal `Response.Err`
  instead of only logging synthesis failures and closing an empty channel.
  Consumers should check `Err` before consuming audio. TTS middleware skips
  error responses while retaining its best-effort, no-retry behavior.
  This addresses the error-transparency concern in Python
  [#3621](https://github.com/agentscope-ai/agentscope/pull/3621), but uses Go's
  response channel rather than Python's realtime `push` exception path.
  Other providers' stream-error behavior is unchanged.

### Added — examples

- **Gin and Echo integration example** (`examples/framework_service/`): serves
  an agent's chat replies as SSE events and exposes its tools through the MCP
  HTTP endpoints, mounted into Gin and Echo routers in one process.
  Demonstrates the net/http interop pattern (native framework handlers for
  streaming, `gin.WrapH`/`echo.WrapHandler` for the MCP handler) and includes
  offline endpoint tests using a scripted model. Adds example-only
  dependencies `github.com/gin-gonic/gin` and `github.com/labstack/echo/v4`
  (both MIT).

### Fixed — RAG

- `LLMReranker` now respects `WithLLMRerankerCacheMax` for oversized rerank
  batches while still scoring every candidate.

### Fixed — hub

- **`GitHubMCPRegistry.Get`/`Install` against live registries:** both GitHub's
  MCP registry (`api.mcp.github.com`) and the official registry
  (`registry.modelcontextprotocol.io`) have retired the legacy detail endpoint
  `GET /v0/servers/{name}` (404 on the literal slash, 400 on the `%2F`
  escape), so `Get` — and with it `Install` — always failed against live
  registries while the fixture-based tests kept passing. `Get` now requests
  `GET /v0.1/servers/{name}/versions/latest` and falls back to the legacy
  endpoint only on a 404 (third-party registries may still serve it); 429/5xx
  and network errors surface directly. When both endpoints fail, the error
  keeps the primary endpoint's not-found semantics with the legacy failure in
  the cause chain. Registry HTTP errors now carry the status code in a typed
  (unexported) error so fallback decisions do not rely on message text, and
  `toCard` reads the top-level `server.version` when `version_detail` is
  absent (the v0.1 detail shape). Known remaining gap, tracked separately:
  entries published under the 2025-09-29+ server schema rename package fields
  to camelCase (`identifier`/`runtimeHint`), which `fromPackage` does not map
  yet, so package-only servers on the new schema are skipped by both `List`
  and `Get`.

### Fixed — Gemini thinking options

- Gemini `Chat` and `ChatStream` now serialize tri-state thinking options instead
  of silently dropping them. Argon/Carbon use the new `WithThinkingLevel` option
  (`LOW`, `MEDIUM`, `HIGH`); incompatible budgets/levels fail before dispatch.
  Unset options retain provider defaults. See [Gemini thinking](docs/model-providers.md#gemini-thinking-v2012).

### Added — Main Thread example and design notes (experimental)

- **Offline example** (`examples/main_thread/`): an edge agent and a cloud
  team (a master with one researcher) share one session through the
  Coordinator, with scripted models and the offline fake classifier. The
  session shows a query the cloud answers with its researcher, a transfer to
  the edge, a query the user names for the edge, and a background task whose
  report wakes the edge; it prints the log, the owner and the ledger, and its
  test checks the session.
- **Design notes**: [Main Thread design](docs/design/main-thread.md) explains
  why the runtime is shaped this way, how it behaves across failures, what
  the benchmark of a prototype measured, the changes outside the packages
  and the open questions, with five figures.
  [Main Thread privacy](docs/design/main-thread-privacy.md) records keeping
  data on the device and untrusted content as future work. The
  [guide](docs/main-thread.md) links both and shows how to run the example.

### Added — Main Thread participants (experimental)

- New experimental package `thread/participant`: `AgentParticipant` runs one
  `UnifiedAgent` as a Main Thread participant (built in two steps:
  `Prepare` returns the agent options and thread tools, then
  `Prepared.Participant` binds the agent), and `TeamParticipant` runs a
  cloud master with sub-agents through `pipeline.TeamPipeline` (members
  never see the thread and must not be given thread tools). A participant
  imports entries into its agent, forwards the reply's events, and reports
  the visible text, the tool digest and the usage of each model call
  (all-zero usage is recorded as unknown). The thread
  tools are `transfer` (called alone; the reply ends with
  `types.ReplyHandedOff`), `assign_task`, `report`, `publish_artifact`,
  `thread_read` and the opt-in `event_read`; the four writing tools are
  external tools answered at their place in the event stream, so they need
  a permission context. Cloud participants implement `thread.Forker` from a
  fork of the last request (`KeepForkToolChoice`, `ForkGuard`).
  `participant.Leased` wraps a tool with a lease on the resource it names,
  and `SystemPromptSection` renders the peers for a system prompt. Tested
  offline with scripted models, including end-to-end sessions with the
  router. See [Main Thread](docs/main-thread.md).
- `thread.Participant.Bind` documents that a participant calls its `Host`
  only after `NewCoordinator` returns.

### Added — Main Thread router (experimental)

- New experimental package `thread/route`: a `thread.Router` for the Main
  Thread `Coordinator`, with three modes (`local_based`, `cloud_based` and
  `hybrid`), host rules and an optional classifier (any
  `classifier.DispatchClassifier`). The decision order is fixed:
  availability, a participant the user named, a tool group the query needs
  that only one side holds, host rules, the classifier, then the mode's
  default. The classifier answers one Choice question over a bounded state
  that holds the query and the participants, and the session's history only
  with `route.Config.IncludeHistory`. Its call is bounded by a timeout (10 s
  by default), including the dispatch authorization. A failed or timed-out
  call, a denied dispatch, an invalid answer, low confidence or a choice over
  `MaxLag` falls through to the mode's default; in `hybrid` that is the
  cloud, whoever owns the session. Tested offline with the fake classifier.
  See
  [Main Thread](docs/main-thread.md#routing-modes-and-the-classifier-layer).
### Added — model card parameter overrides

- `ModelCard.ParameterOverrides` parses and exposes each card's
  `parameter_overrides` section (hidden, default, anyOf, …) instead of
  dropping it, so model-list APIs can serve it to consumers. Part of #138.

### Added — internal W4-A copy foundation

- Add an internal allowlisted deep copier with explicit resource limits and
  independent mutable storage for later retention-preview work. This does not
  expose a snapshot API or alter agent/compression behavior.

### Added — Main Thread coordinator (experimental)

- New experimental package `thread`, as proposed in
  [#117](https://github.com/agentscope-ai/agentscope-go/issues/117): a cloud
  participant and an edge participant share one session through an
  append-only log (`MemoryStore`, or `FileStore` with one fsynced JSON line
  per batch). A `Coordinator` is the only writer. It keeps one foreground
  owner with an epoch that guards reply and owner-change writes, routes
  at query boundaries through a `Router` (or stays with the owner), delivers
  steering at the owner's next boundary, fails a failed owner's request over
  to the other side and resumes the request a stopped process was answering.
  It commits transfers, background tasks and reports, imports what a
  participant lacks before each activation (a clear with the newest peer
  summary for an edge handover, otherwise a budgeted or chunked import for
  the edge and a full import for the cloud) and schedules summaries a
  `Forker` writes. A shared usage ledger, an opt-in tool-output list and
  leases come with it.
- The report that ends a task records how it ended (`Task.End`: the
  assignee's finish reason, or `TaskUnfinished` for a task recovery found
  unfinished), and assign entries reach the event stream, so a host can
  follow tasks from the log without parsing text. There is no task state
  machine; see the
  [note on `taskenvelope`](https://github.com/agentscope-ai/agentscope-go/issues/117#issuecomment-6769407061).
- The log has no privacy classes: every participant reads every entry.
  Tested offline with scripted participants. See
  [Main Thread](docs/main-thread.md).

### Added — agent seams for a session shared by several agents (experimental)

- Opt-in `agent` seams for a host that runs several agents over one shared,
  append-only log, as proposed in
  [#117](https://github.com/agentscope-ai/agentscope-go/issues/117). They are
  inert unless used: an agent that does not use them sends the same requests
  and writes the same checkpoints as before.
  - `ApplyThreadUpdate`, `WithThreadInput`, `WithBoundaryInput`, `ThreadView`
    and `ThreadSeqOf` import log entries, install a summary another agent
    wrote (`PeerSummary`) and move the agent's cursor
    (`AgentState.ThreadCursor`) in one state update. Boundary input applies at
    the certified reasoning boundary that `Conversation` steering uses.
  - `WithForkCapture`, `ForkSnapshot` and `ForkSummary` write a summary from
    a copy of the agent's last model request, so the provider can serve the
    shared prefix from its cache, without touching the main context.
    `ApplySummary` installs it between replies; `OfferSummary` (checkpointed
    as `AgentState.SummaryOffer`) hands it to the next compression trigger,
    which applies it like a background precompression result. A snapshot,
    an offer or a background result applies only while the context still
    holds the same messages up to its boundary, in the same order, so a
    peer summary that removes entries before the boundary makes it stale.
    Both ways of installing a summary keep its boundary message raw: a
    reply that ran on after the snapshot added its later rounds to that
    message, and the summary does not cover them. An offer whose bounds do
    not fit the context, that keeps no message, whose summary is blank or
    that carries no digest is dropped and the trigger compresses
    synchronously. Like background precompression, offers are off under
    `WithContentBlockCompaction`.
  - `CompactStrict` compacts now and leaves the state unchanged on any
    failure, an empty summary included.
  - `ContextConfig.ThreadSummaryTokens` and `SetThreadSummaryTokens` set the
    budget the agent's own summary shares with a peer summary.
  - `MarkHandedOff` ends the reply with the new `types.ReplyHandedOff`
    (`"handed_off"`) after the current tool step, without another model
    call. Like an interrupted end it cannot be swallowed by `OnReply`
    middleware; `TeamRun` treats it as a normal end, the goal pipeline as
    not completed, and reply recovery does not resume it.
    `WithExclusiveTools` answers a model response that mixes an exclusive
    tool with other calls with error results, running none of them.
  - `SubmitExternalResultContext` and `SubmitUserConfirmContext` submit an
    answer with a context, replacing a value that a finished reply left
    unread.

  The between-replies seams return `ErrReplyInProgress` while any reply core
  still runs, even after its event stream closed. Tested offline with
  scripted models.

### Added — shadow-mode permission advice

- An offline-first `permission_advisory` example combines classifier advice with
  unchanged interactive permission confirmation, with optional local inference
  and redacted lifecycle auditing.
- `permission.Decision.Origin` identifies only the Default-mode fallback Ask
  (`default_ask`); other engine outcomes have unknown origin. Eligible decisions
  now serialize this additional field. See the [guide](docs/permission-advisory.md)
  for compatibility and host ownership limits.

### Added — plan after the newest user message (experimental)

- `agent.WithPlanAfterLatestInput()` injects the `WithPlanTool` plan message
  right after the newest user message in the context instead of after the
  summary. With the plan ahead of the history, every plan update made the
  whole history miss the provider's prefix cache on the next call; now the
  history before the current turn stays cached. The plan never follows a
  reply's tool steps, so they keep following their own user message; on a
  reply's first call it directly follows the new input.
  `GenerateStructuredResponseWithUsage` uses the same layout; the default is
  unchanged, and the effect on answer quality has not been measured.

### Added — stale-write check for shared workspaces (experimental)

- `tool.ReadCache.SetRejectStaleWrites(true)` makes `Write` refuse to replace
  a file whose content is not the version the agent last read or edited, so
  agents with separate caches sharing a workspace cannot overwrite each
  other's changes from an old copy. `Read` records the content's SHA-256
  (`ReadCacheEntry.Hash`) and, while the check is on, always reads the file;
  the edit tools record their own results. Edits are not refused. The check
  runs just before the write and is not a lock. The setting is off by default
  and is not saved with the cache; `Read` records the hash either way.
  `ReadCacheEntry.Hash` is omitted when empty, and an older build ignores it
  when it loads a saved cache. See
  [stale writes](docs/tools.md#stale-writes-on-a-shared-workspace-experimental).

### Changed — shared Responses message conversion

- **BREAKING (behavior)** The Responses provider and public formatter now use
  the same ordered conversion. Public formatter output retains full reasoning
  items, native tool-result images and original call IDs; hints become user
  segments in place. Single-text segments use string content, and empty/unsupported turns
  follow the provider's existing fallback. Consumers inspecting formatter
  maps must accept string or array content. Part of #125 (F1).

### Changed — checkpoint schema version 3

- **BREAKING (constant value)** `agent.StateSchemaVersion` is now 3 (it was 2
  on `main` and 1 in `v2.0.11`); `apidiff` reports the value change. It is
  the newest schema `LoadCheckpoint` accepts, not the version every
  checkpoint carries: `SaveCheckpoint` and `ForkSession` still stamp the
  lowest version that holds the state, 1 by default, 2 with reply-recovery
  counters, and 3 only when the agent holds thread state (a peer summary or
  a thread cursor). Checkpoints of agents that do not use the thread seams
  are written as before, so older builds keep reading checkpoints stamped 1,
  and those stamped 2 wherever they read reply recovery's schema today. A
  build from before this change rejects a checkpoint stamped 3.
  **Migration:** code that stamps `SchemaVersion: agent.StateSchemaVersion`
  on a state it persists itself now writes 3; stamp the version the state
  needs (1 for plain conversation state) if older builds must read it. Code
  that compares a loaded version with `StateSchemaVersion` to recognize a
  current checkpoint should compare with the version it needs. The new
  `AgentState` fields (`summary_offer`, `peer_summary`, `thread_cursor`) are
  omitted when empty; an older build ignores them, which drops a summary
  offer, the one new field that does not raise the version (the trigger then
  compresses synchronously).

### Fixed — embedding cache endpoint isolation

- Scope OpenAI-compatible and Gemini cache keys to their endpoint and adapter
  family so a shared cache cannot return a different endpoint's vectors. Entries
  written with old keys are repopulated on demand.

### Fixed — embedding

- `OpenAICompatEmbeddingModel` rejects responses whose embedding count differs
  from the batch input count without caching them, and refetches cached entries
  whose vector count does not match the input count (#138, item 24; Python
  [#4234](https://github.com/agentscope-ai/agentscope/pull/4234)).

### Fixed — multi-agent message names for Chat Completions

- Agent names now keep legal dashes and dots, and each run of the characters
  the API rejects in `name` fields (whitespace — including Unicode whitespace
  such as non-breaking and ideographic spaces — and `<|\/>`) collapses to one
  underscore, so free-text names no longer cause 400s. Part of #138.

### Fixed — Chat Completions formatter errors

- Return formatter errors before HTTP dispatch in buffered and streamed
  OpenAI-compatible calls, preserving the cause instead of flattening the
  entire history to plain text. Part of #125 (O4).

### Fixed — Responses image and hint input

- Preserve direct URL/base64 images and hints in buffered and streamed
  Responses requests. Hints become user input at their original position,
  retaining text and images in order. Part of #125 (O3).

### Fixed — in-memory message bus replay

- Replay reads return independent payload bytes, so changing a returned entry
  cannot alter the log seen by later readers.

### Fixed — Anthropic tool-result error flag

- Failed tool results now reach the Anthropic Messages API with
  `is_error: true`; only `ToolResultError` gains the flag and other states
  keep the plain `tool_result` shape. Local fixtures cover the formatter and
  both call paths; no live API result is claimed. Part of #138.

### Fixed — Responses named tool choice

- Encode a named tool choice as a function object in buffered and streamed
  Responses requests instead of sending the tool name as an invalid string.
  Part of #125 (O5).
### Fixed — Moonshot K3 wire shape

- Kimi K3-series models now send their token budget as
  `max_completion_tokens`, keep `temperature`/`top_p` and the `thinking`
  switch off the wire, and offer no disable-thinking option to the
  structured-output fallback (they always think). Older Moonshot models are
  unchanged. Local fixtures cover both call paths; no live API result is
  claimed. Part of #138.

### Added — model card parity refresh

- Cards from Python AgentScope at 3fef100e: the claude 5-5 family and
  fable-5-1, the gpt-6 family, gemini 3.7/3.8-flash and 4-argon/carbon,
  kimi-k3.1-pro/-highspeed, dashscope, ollama, deepseek and xAI additions,
  MiniMax cards, and a new `volcengine` set. `claude-sonnet-4-5` is now
  deprecated per upstream. 112 cards total across 10 providers. Part of #138.

### Fixed — Anthropic tool-result history

- Split merged assistant/tool-result history into Anthropic assistant/user
  messages, preserving parallel results and subsequent assistant segments.
  Multi-agent sender labels no longer precede tool results. This fixes tool
  continuation with UnifiedAgent; public formatter output can contain multiple
  messages per input. Local fixtures cover both call paths; no live API result
  is claimed. Part of #125.

### Fixed — Gemini tool-call thought signatures

- Thinking models require a function-call part's `thought_signature` echoed
  back with the same history part; the adapter now stashes it in
  `ToolCallBlock.Extra` and restores it on the wire, for both buffered and
  streamed responses. The public Gemini formatter also echoes signatures
  through `Format` and `FormatMultiAgent`. Local fixtures cover both call
  paths; no live API result is claimed. Part of #138.

### Fixed — Gemini tool error results

- The Gemini formatter and model request converter send `ToolResultError`
  details under `functionResponse.response.error`. Other states retain the
  existing `result` key for compatibility. Tool names, output conversion and
  stored history are unchanged. This follows the error mapping in
  [Python #3947](https://github.com/agentscope-ai/agentscope/pull/3947), while
  deliberately retaining Go's existing success key instead of Python's `output`.

### Fixed — Anthropic thinking history

- Preserve redacted thinking data in buffered and streamed responses and retain
  empty thinking blocks carrying signatures when formatting follow-up history.
  Existing message types and serialization are unchanged. Part of #125 (A2).

### Fixed — tool text truncation

- Tool text uses a more conservative estimate for non-ASCII content. The
  retained head and tail, truncation marker, and any offload reference share
  the same estimated budget.

### Fixed — buffered Chat Completions stop reasons

- Preserve normalized `finish_reason` on buffered OpenAI-compatible responses,
  including length truncation, tool calls and content filtering, matching the
  streaming path. Partial content and usage remain intact; unknown nonempty
  reasons pass through. Part of #125 (O1).

### Fixed — Responses tool-call identifiers

- Preserve original Responses `call_id` values through buffered/streamed
  parsing and history replay, including tool results correlated by item ID.
  Missing call IDs retain the existing fallback. Part of #125 (R1).

### Fixed — Anthropic manual-thinking budgets

- Clamp automatic thinking budgets to the 1024-token minimum. The default
  thinking call now uses a 2048-token output limit and 1024-token thinking
  budget. Reject explicit budgets below 1024 and overflowing limit growth
  before dispatch. Configured/default limits may grow to fit a budget plus
  1024 tokens; explicit per-call output ceilings remain hard limits. Other
  thinking modes and MiniMax policy are unchanged. Part of #125 (A4).

### Fixed — JSON session write failures

- A failed JSON session `Set` or `Delete` preserves the previous entries in
  the open session, so later writes can continue from the saved state.

### Fixed — explicit Messages tool-choice none

- Anthropic and MiniMax Messages requests now retain an explicit
  `tool_choice: {"type":"none"}` when tools are supplied, rather than silently
  falling back to the provider default. Unset choice and no-tools behavior are
  unchanged. Part of #125 (A3).

### Fixed — RAG retrieval and parsing

- In-memory retrieval rejects non-positive `topK`. The text parser drops a
  leading UTF-8 BOM, and the Word parser extracts WordprocessingML run text
  with its tabs and breaks.
- Qdrant queries use the collection's vector metric so larger document
  scores consistently represent greater relevance.
- The PowerPoint parser extracts slide text from ISO Strict `.pptx` files
  as well as Transitional files.

### Fixed — summary over an empty fork snapshot

- `UnifiedAgent.ApplySummary` (experimental) now refuses a fork snapshot
  taken (`ForkSnapshot`) while the agent's context was empty, as
  `OfferSummary` already did, and changes nothing. Before, it replaced the
  agent's summary and reported success although the snapshot covered no
  message to replace.

### Fixed — knowledge base query limits

- `SimpleKnowledgeBase.Query` rejects non-positive `topK` before calling
  the underlying index, regardless of the backend.

### Fixed — background precompression

- With `ContextConfig.PrecompressRatio` set, a context that is still at the
  compression trigger after a ready background summary is applied now also
  compresses synchronously, instead of continuing above the trigger. This
  applies to the automatic trigger and to the `compress_context` tool at its
  lower threshold; `Compact` and context-overflow recovery still apply the
  ready summary alone.
- A blank (whitespace-only) background summary is discarded like a failed
  generation instead of replacing the summarized history; the trigger then
  compresses synchronously. As after a failure, the next round starts a new
  background generation. The synchronous path still accepts a blank summary,
  so a model that always returns blank fields still ends with one.

### Fixed — CI API compatibility gate

- The `api-compat` workflow now fails pull requests on incompatible changes to
  Stable-tier APIs; the pinned apidiff exits 0 when it reports them, so the check
  had failed only on package-load errors (#118). A pull request fails only for
  changes since the latest v2 tag that its base does not already have, unless
  it carries the `breaking-change` label; pushes to `main` still only report.
  Any apidiff failure now fails the run after every package is checked,
  including labeled pull requests and pushes. The check runs locally with
  `bash .github/scripts/api-compat.sh origin/main`.

### Changed — OpenAI Responses status

- The OpenAI Responses adapter now sets `ChatResponse.Error` when a response's
  `status` is present and not `completed` (for example cut at
  `max_output_tokens`), in `Chat` and in the final `ChatStream` response;
  `response.incomplete` and `response.failed` stream events end the stream.
  Content, response ID and usage are kept; the error names the status and the
  incomplete reason or the error code and message, so a `response.failed` with
  `context_length_exceeded` is recognized by `model.IsContextLimitExceeded`.
  Before, a buffered `Chat` response, or a `response.completed` event reporting
  another status, looked complete; a stream ending in `response.incomplete` or
  `response.failed` already failed, with a generic truncation error and without
  usage. On the buffered agent path (`agent.WithModelStreaming(false)` or any
  middleware installed) such a response now emits `model_partial_response`, so
  `TeamRun` and the goal pipeline fail a partial answer they used to accept.

### Fixed — host answers matched by reply ID

- `UnifiedAgent` drops an external result or a user confirmation whose
  `ReplyID` names a reply other than the waiting one, and the call keeps
  waiting for its own answer. Tool-call IDs can repeat across replies (Gemini
  numbers them per response), so a late answer to a canceled reply could
  answer, or approve, a later reply's call with the same ID. An empty `ReplyID`
  still matches, so hosts that leave it empty keep tool-call-ID matching, and
  with it this exposure; in this repository, the `app` confirm handler and the
  legacy `service` confirm endpoint send none. A call that a reply resumed
  from a plain checkpoint asks again also accepts the reply ID the checkpoint
  held, so an answer to the request seen before the restart still reaches it;
  entries of such a batch parked for other calls answer only calls that accept
  the same reply ID. Hosts must set `ReplyID` to the request event's `ReplyID`
  or leave it empty: an answer carrying any other value is now dropped.
- A waiter whose reply context ended before it reads no longer takes a queued
  answer. Before, a canceled reply could take one at random, running an
  approved tool after cancellation or, while its core outlived its stream,
  consuming an answer meant for the next reply.

### Fixed — loop hooks around resumed tool calls

- The loop hooks' `BeforeToolExec` and `AfterToolExec` (`agent.WithLoopHooks`)
  now also run around the awaiting calls a reply re-prompts after a restore:
  asking or submitted calls restored with `WithState`, picked up by the next
  reply or, for submitted calls, by `ResumeReplyStream`. As on the ordinary tool
  path, they bracket the confirmation wait or external handshake and a denied
  outcome, and receive `StateAct`; no transition to `StateAct` is reported for
  these calls. `MetricsHook` and `TracingHook` now count and trace them.

### Added — `OpenAIConfig.Formatter`

- `OpenAIChatModel` now accepts an optional `Formatter` (defaults to
  `formatter.NewOpenAIFormatter()`, so existing callers are unaffected).
- Motivation: thinking models such as DeepSeek require the previous turn's
  `reasoning_content` to be passed back. The default formatter has
  `SupportsThinking == false` and never emits the field, so multi-turn tool calling
  fails with `The reasoning_content in the thinking mode must be passed back to the API.`
  Passing `formatter.NewDeepSeekFormatter()` fixes it. Response parsing already turned
  `reasoning_content` into a `ThinkingBlock`; only the request side was missing a hook.

### Added — local Piccolo example

- `examples/piccolo` demonstrates Binary, Choice and Score decisions through the
  existing Jev adapter, using synthetic HTTP fixtures by default and an explicit
  local live opt-in. The [guide](docs/piccolo.md) pins the W1-tested CPU setup and
  records runtime-specific HTTP behavior and the observed Metal startup failure.

### Fixed — UnifiedAgent permission middleware wiring

- **Behavior change:** registered `OnCheckPermission` hooks now wrap deterministic
  engine checks for fresh sequential non-external `ReplyStream`/Conversation
  tool calls. Previously these hooks were ignored. No-middleware defaults are
  unchanged. Buffered Reply, resumed/restored work, external tools, concurrent-dispatch
  batches and loop/orchestrator checks retain their prior behavior. Hook input
  snapshots are read-only and errors, cancellation and invalid decisions prevent
  execution. This adds no classifier or automatic-approval policy; see the
  [coverage contract](docs/middleware.md#oncheckpermission).

### Changed — Anthropic stream accumulation

- Long, fragmented Anthropic-compatible streams (the parser is shared with MiniMax)
  now accumulate text, thinking, tool input and signatures through per-block buffers
  instead of repeated string copying. Incremental deltas and final responses are
  unchanged.

### Fixed — Anthropic buffered stop reason

- Buffered `Chat` responses no longer drop the normalized provider stop reason.

### Fixed — Anthropic per-call output limits

- Per-call `WithMaxTokens` is now honored by `Chat` and `ChatStream`; thinking
  budgets conflicting with an explicit per-call cap are rejected before dispatch.

### Added — opt-in local System One verification

- Jev's live contract test and the managed routing evaluation example accept
  explicit loopback endpoint/served-model overrides via `SYSTEMONE_LOCAL_*`.
  Hosted defaults and generation endpoint validation remain unchanged. Local
  HTTP fixtures cover configuration plumbing; live Piccolo verification remains
  separate. See [local verification](docs/jev.md#local-system-one-configuration-w0).

### Added — MiniMax Messages adapter

- `model.NewMiniMaxChatModel` supports direct text/tool calls, adaptive thinking,
  output effort and streaming through MiniMax's Anthropic-compatible endpoint.
  Per-call output limits, stop reasons, thinking signatures and cache usage
  are retained. Positive thinking budgets are rejected. App credential/provider
  registration remains deferred. See [provider configuration](docs/model-providers.md#minimax)
  and the [example](examples/minimax/).

### Added — Volcengine Ark chat

- `model.NewVolcengineChatModel` supports direct Ark Chat Completions calls,
  SSE streaming, tool calls and explicit thinking/reasoning-effort controls.
  Positive thinking-token budgets are rejected; use a zero budget for the toggle.
  App credential/provider registration is deferred. See
  [provider configuration](docs/model-providers.md#volcengine-ark) and the
  [example](examples/volcengine/).

### Added — owner-scoped Agent Service

- Experimental `service.NewScoped` combines request-aware agent construction
  with owner-scoped session access and listing. Identity resolution precedes
  body reads/limits; scoped JSON requests are bounded complete documents.
  Scoped streams retain server tool-call metadata for owner confirmation and
  use reply-owned input. A session admits one scoped reply until its cores exit.
  Existing `New`/`AgentFactory` defaults remain unchanged. See
  [the guide](docs/scoped-service.md) and offline `scoped_service` example.

### Fixed — file memory delete failures

- Keep the live `middleware/memory.FileStore` snapshot unchanged when a delete
  cannot be persisted, so reads stay consistent and the deletion can be retried.

### Added — OpenAI-compatible agent serving

- Experimental `openaiserver` exposes streamed/non-streamed text Chat
  Completions and model discovery through a standard `http.Handler`. Each
  request owns its agent and hydrated history; deployment tools retain their
  permission checks. Body/concurrency/deadline limits and disconnect
  cancellation bound execution, with admission held through core cleanup.
  See [the guide](docs/openai-serving.md) and offline `openai_server` example.

### Added — serial named-member teams

- Experimental `pipeline.TeamPipeline` runs named-member assignments serially,
  retaining member history within a run and routing participant confirmation
  and external results through a validated host input API. Only the final model
  round's text returns to the leader; member errors, interruption and iteration
  exhaustion remain non-success results. Factories create fresh agents per run,
  and cancellation joins accepted cores before ownership is released.
  See [the guide](docs/team-pipeline.md) and offline `team_pipeline` example.

### Fixed — JSON repair string preservation

- Preserve commas inside quoted strings when repairing trailing commas in
  malformed JSON, including schema-guided tool arguments.

### Added — bounded goal execution

- Experimental `pipeline.GoalPipeline` runs an executor and verifier with
  bounded attempts, explicit outcomes and partial result history. UnifiedAgent
  adapters correct report/verdict output without re-executing work and create a
  fresh verifier per check. This first stage supports non-interactive text goals.
- Experimental `UnifiedAgent.GenerateStructuredResponseWithUsage` generates
  reports through model-call middleware from an internal conversation snapshot,
  preserving known usage across compatibility attempts and errors. Each call
  isolates its middleware context so reply metadata cannot leak into the caller.
  See [the guide](docs/goal-pipeline.md) and offline `goal_pipeline` example.

### Fixed — provider retry cancellation

- OpenAI and Anthropic `Chat` calls honor caller cancellation and deadlines
  during retry delays, and check cancellation before sending an attempt.

### Changed — agent loop resilience

- **Model-call retry policy (behavior change):** with `ModelConfig.MaxRetries`
  unset, `UnifiedAgent` now attempts a model call up to 3 times (was 1) before
  failing the reply, with full-jitter exponential backoff starting from
  `RetryDelay`. Only errors classified as transient (`model.IsRetryableError`)
  are retried; permanent errors (4xx other than 429) fail fast on the primary
  and still fall through to `FallbackModel`. Buffered and streaming paths share
  the policy.
- **Established stream replay:** a provider stream that fails before publishing
  any text/thinking delta is re-attempted, since replay is invisible to
  consumers. A stream that fails after publishing deltas still fails the reply
  (partial output cannot be replayed without duplication); this narrows the
  previous "established streams are never retried" behavior from #17.
- **Context-window overflow recovery:** when a provider rejects a request as
  too large (detected via the new `model.IsContextLimitExceeded`, which honors
  `errors.ErrModelContextLimit` and the documented Anthropic/OpenAI/Gemini/
  Ollama/DashScope/Moonshot wordings), the reply loop shrinks the context —
  truncating oversized tool results first, then forcing a summarizing
  compaction — and retries the same step, bounded at 3 recoveries per round.
  Previously the reply failed immediately. Emits a `context_overflow_recovery`
  custom event per attempt. When the agent never configured a `ContextConfig`,
  the recovery arms the default one, so auto-compaction stays enabled for the
  agent's remaining lifetime after the first overflow.
- **Streamed tool calls with broken arguments** (e.g. JSON truncated mid-stream)
  are committed and answered with a parse-error tool result so the model can
  re-issue the call, instead of failing the whole reply; formatters already
  repair such arguments for wire validity on later rounds. Tool calls without a
  name still fail the reply as stream corruption. This narrows the #17
  "incomplete tool calls are not committed" behavior.
- **Tool-result truncation keeps head and tail:** `agent.TruncateToolResult`
  now elides the middle with a `<<<TRUNCATED: N bytes elided>>>` marker instead
  of cutting at a prefix `<<<TRUNCATED>>>` marker, since shell-log errors live
  at the tail and file structure at the head. Cuts land on rune boundaries so
  truncated output stays valid UTF-8. `agent.SplitToolResultForCompression`
  keeps its prefix contract.
- **Compression trigger grounded in actual usage:** the automatic compression
  estimate now takes the max of the byte heuristic and the provider-reported
  total input tokens of the last successful model call
  (`ChatUsage.EffectiveInputTokens`; the new `ChatUsage.TotalInputTokens` field
  carries Anthropic's cache-inclusive total, which its `input_tokens`
  excludes), so CJK/JSON-heavy or cache-hit contexts — both systematically
  under-counted — compact before the provider rejects the request. The floor
  resets on every compaction.

### Changed — permission rule matching

- **BREAKING (behavior)** **Bash/Shell permission rules match conjunctively
  across subcommands:** an allow rule for `git status:*` no longer covers
  `git status && rm -rf /` — every subcommand of a compound command
  (`&&`/`||`/`;`/`|`, command substitutions included) must match an allow rule
  for the invocation to be allowed, while a deny rule fires when ANY
  subcommand matches it. `tool.MatchRule` gains the sibling entry points
  `MatchAllSubcommands`/`MatchAnySubcommand`, and the permission engine uses
  them through the new `permission.CompoundRuleMatcher` interface when a
  checker's tool supports AST analysis. Commands that fail to parse no longer
  fall back to substring matching: they simply do not match, so unparseable
  invocations degrade to Ask instead of inheriting an allow rule. Plain
  single commands are unaffected.

### Changed — project instructions

- **Layered instruction files (behavior change, codex AGENTS.md parity):**
  `LoadProjectConfig` now collects instruction files (CLAUDE.md / AGENTS.md /
  README.md, first match per directory) from the project root down to the
  working directory and concatenates them root→cwd, so deeper, more specific
  instructions land last. The layering anchors at the nearest ancestor with a
  `.git` entry instead of stopping at the first directory carrying an
  instruction file — a nested CLAUDE.md stacks on the root one rather than
  replacing it. Without any `.git`, the historical single-file lookup via
  `FindProjectRoot` applies. The concatenated payload is capped at 32 KiB
  (rune-boundary cut with a truncation marker) to keep oversized docs from
  crowding out the working context.

### Added

- Experimental `classifier/bailian` for Alibaba Cloud Model Studio System One:
  typed Binary/Choice/Score decisions, Bailian-specific limits, guarded single
  HTTP attempts and unknown-usage preservation. Shares an internal wire codec
  with Jev, retaining Jev's existing API and limits. Includes offline fixtures,
  executable examples and an opt-in live check; see the [guide](docs/bailian.md)
  (#69, #16).
- **Background pre-compression** (`ContextConfig.PrecompressRatio`): when set
  below `TriggerRatio`, the agent starts generating the compaction summary in
  a background goroutine once the estimated context crosses the lower ratio,
  off the reply's critical path. When the hard trigger later fires (or
  `Compact` is called), a result whose snapshot is still valid — same base
  summary, context prefix intact — applies instantly; stale or missing
  results fall back to the synchronous path. The applied summary covers the
  snapshot prefix, so messages appended since stay raw (a slightly earlier
  next compaction in exchange for hidden latency). Background usage flows
  through the same per-reply accounting as synchronous compression, with a
  final drain at reply end so a generation finishing during the last model
  call is still attributed to the reply that caused it. Disabled by default
  and unavailable with `WithContentBlockCompaction`; a failed background
  generation is discarded (the synchronous path owns retries and fallback).

- **MCP elicitation** (codex `Op::ResolveElicitation` parity): MCP servers
  can now ask for user input in the middle of a tool call. Set
  `ElicitationHandler` (`mcp.ElicitationHandler`, with transport-neutral
  `ElicitRequest`/`ElicitResponse` carrying accept/decline/cancel plus form
  content) on `mcp.StdioConfig` or `streamablehttp.Config`; the client then
  declares the elicitation capability during initialize and resolves
  `elicitation/create` requests through the handler. Without a handler the
  capability stays undeclared and such requests fail fast with -32601, as do
  unknown server-initiated methods on stdio — previously a server request
  with a string ID was silently dropped, hanging the server's in-flight tool
  call. The stdio handler runs synchronously on the wire read loop (other
  calls block meanwhile); the bare-POST `mcp.HttpClient` has no inbound
  channel and does not support elicitation.

- **`web_search` tool** (`tool.NewWebSearchTool`, codex parity): the model
  searches the web through a host-injected `SearchFunc`, keeping provider
  credentials and ranking outside the library — no new dependency. Read-only
  and concurrency-safe; results are ranked title/URL/snippet hits, with
  `limit` defaulting to 5 and capped at 10.

- **User shell commands** (`Conversation.RunUserShellCommand`, codex `!`
  parity): a user-typed shell command runs outside the model loop through
  the platform shell with process-group isolation; merged stdout/stderr
  stream as `user_shell_output` conversation events and a `user_shell_end`
  event carries exit code and duration. The command never enters model
  context and, being user-initiated, runs without the permission engine —
  never route model-generated commands through it.

- **Model stream idle timeout** (`ModelConfig.StreamIdleTimeout`, codex
  `stream_idle_timeout` parity): a stream silent past the timeout — between
  setup and the first chunk, or between chunks — is treated as a transport
  failure: retried while nothing was published, failing the reply once
  partial output escaped (never replaying rendered deltas). Unset selects a
  5-minute default, so a wedged provider stream can no longer hang a reply
  forever; a negative value disables the guard. Buffered (`Chat`) calls are
  unaffected — provider transport timeouts govern those.

- **Per-reply `turn_stats` custom event** (codex token-count parity): every
  reply now reports its aggregate usage alongside the terminal ReplyEndEvent —
  model calls, tool calls, iterations, duration, summed input/output/cache
  tokens and the final provider-reported context fill
  (`last_input_tokens`). Failed and interrupted replies report partial usage
  so hosts can account burned tokens. Emitted before the end event on direct
  terminal paths and right after the delivered end event when middleware
  round-swallowing is in play (a swallowed round never publishes
  partial-turn stats as final).

- **`update_plan` tool** (`agent.WithPlanTool`, codex parity): the model
  maintains a visible step plan — `{explanation?, plan: [{step, status}]}`,
  at most one `in_progress` — stored in `AgentState.Plan` (new checkpointed
  field), so the tracker survives compression and crash-resume. The plan is
  re-injected into the model input after the summary on every call (and
  counted in the compression split accounting), and each successful update
  emits a `plan_updated` custom event for hosts to render live. The tool is
  read-only for permission purposes (explore mode does not gate planning) and
  deliberately not concurrency-safe: updates are ordered state transitions.

- **`get_context_remaining` tool** (`agent.WithContextRemainingTool`, codex
  parity): reports `{"tokens_left": N|null}` — the usage-grounded estimate
  (max of the byte heuristic and the last provider-reported input tokens)
  subtracted from the resolved context window. The model can check its budget
  before starting an expensive subtask or deciding to compress early.

- **Compression quality knobs** (`ContextConfig.CompactStrategy`,
  `ContextConfig.SummaryMaxTokens`): `CompactStrategyFreshWindow` folds the
  entire history into the summary instead of reserving a tail of recent
  messages (codex `/compact` parity; default stays `reserve_tail`).
  `SummaryMaxTokens` bounds the generated summary (default: window/32 clamped
  to [1024, 8192]) with middle-elision on overflow, so a runaway summary
  cannot silently re-inflate the window it freed. The default compression
  prompt now carries a budget sentence and instructs preserving exact file
  paths, commands and error messages verbatim. Fresh-window compaction never
  strands an in-flight tool call: the split reserves the trailing open pair
  (a zero reserve would orphan the result that lands right after, which
  providers reject outright) — with nothing in flight at most the trailing
  message survives.

- **`UnifiedAgent.ForkSession`** (codex thread-fork parity): branches the
  current session by snapshotting state through the checkpoint serialization
  path and persisting it under a new session ID — context, summary, plan and
  permission grants included — without touching the live session or its
  checkpoint. The fork starts at a clean reply boundary (reply ID and
  recovery counters cleared) and is a between-replies operation by contract.
  Pair with `LoadCheckpoint` + `WithState` to run the branch.

- **Durable permission rules learned from approvals**
  (`permission.RuleStore`, `Engine.SetRuleStore`,
  `Engine.AddRulePersistent`, `config.NewSettingsRuleStore`): when a user
  approves a tool call with "always allow"-style rules, the agent writes the
  rule through the configured store — the settings implementation appends to
  `.agentscope/settings.local.json` (local overrides, not committed with
  shared project settings) in the same format `LoadProjectConfig` reads back,
  so learned rules apply to future sessions. On store failure the rule is NOT
  applied in memory by the engine (a believed-persisted policy silently
  reverting next session is the dangerous failure); the agent logs a warning
  and falls back to in-memory so the approved call can still proceed.
  `Engine.AddRule` keeps its in-memory-only behavior for configuration-loaded
  rules — they must not be written back.

- **Workspace-jail grants for file tools** (`tool.WithWorkspaceGrants`,
  `tool.WorkspaceEscapeError`/`WorkspaceEscapeInfo`, grant suggested rules via
  `permission.NewGrantDirRule`, `Engine.AddWorkingDirectory`/
  `GrantedDirectories`/`SnapshotContext`/`MergeWorkingDirectories`): when a
  file tool under a `tool.WithWorkspaceRoot` jail rejects a path outside the
  root, the error response now carries typed escape metadata
  (`tool.WorkspaceEscapeMetaKey`) and the agent intercepts it BEFORE emitting
  a result: it prompts the user to grant access to the path (the path itself
  when it exists — a file grant does not widen to its whole directory — or the
  parent directory for a path yet to be created; a session-scoped
  `grant:dir:<path>` suggested rule), records the grant in
  `permission.Context.WorkingDirectories` — a field that was previously dead
  — and re-executes the call once with the widened jail. Every working
  directory in permission scope (host-declared and granted) now widens the
  jail on every tool execution. Grants are checkpointed with the agent state
  (checkpoints now sync `PermissionCtx` from the engine, previously it was
  never saved) and merged back on resume; they are intentionally NOT written
  to the rule store, matching per-session sandbox-escalation semantics.
  Concurrent tool batches cannot prompt (their event channel is nil) — the
  escape error stands there and the model can retry the call on its own.
  Denied prompts return the escape error with a denial note so the model can
  pick another approach. Bash/Shell commands are unaffected: their escape
  surface is the command text, which the permission rules already cover.

- Experimental persistent shell sessions (`tool.ShellManager` with the
  `Shell`/`ShellStdin` tools, codex unified_exec parity): a long-running
  shell process per named session whose working directory, exported variables
  and foreground command survive across tool calls. Commands returning within
  `yield_time_ms` report done with their exit code; longer commands keep
  running and are polled or fed via `ShellStdin` (e.g. answering `read`
  prompts). Output keeps head and tail within a byte budget, eliding the
  middle. Cancelling a turn kills the session's process group (the session is
  dropped and transparently recreated on next use). `Shell` reuses the `Bash`
  permission pipeline (injection/danger heuristics, rule matching, rule
  suggestions) under its own tool name. Requires a POSIX shell;
  `NewShellManager` fails on Windows shells. The tools are opt-in: register
  them via `Toolkit.AddGroup` (they are not in `NewEnhancedToolkit`'s default
  set). Known limitations: commands must be single-line (heredoc bodies can be
  fed via `ShellStdin`); `exit`/`exec` terminate the session and reset its
  state; there is no PTY, so control bytes are literal input; `ShellStdin`
  inherits the session command's earlier permission check rather than applying
  codex-style per-write approval. See STABILITY.md for the Experimental tier
  note.

- Experimental `agent.Conversation` (`UnifiedAgent.NewConversation`): a
  persistent turn kernel with session semantics for chat-style hosts.
  `Submit` queues user input — starting a turn when idle, or steering it into
  the active turn at the certified boundary (a StateReason iteration, where no
  tool call awaits its result, so injection can never split a
  tool_call/tool_result pair) — with an immediate checkpoint and a
  `conversation_input_injected` event per batch. `Interrupt` cancels the turn
  context (killing in-flight tool processes), still delivers the terminal
  `ReplyEnd` on the session-lifetime stream, appends a model-visible
  interruption marker, and retains pending input for the next turn — a
  deliberate divergence from codex, which discards pending input on
  interrupt. `Compact` queues a forced compression to the same boundary, or
  runs immediately between turns. While a conversation is active, direct
  `Reply`/`ReplyStream`/`ResumeReplyStream` calls are rejected; `Close`
  releases the agent. See STABILITY.md for the Experimental tier note.
- Experimental `taskenvelope` package: the subtask-envelope delegation-state
  contract from issue #67, as a self-contained reference implementation. It
  models the v2 state machine (T1–T12 + T2b; see `taskenvelope/DESIGN.md`) with
  a single-writer decision point, an atomic on-disk ledger, the
  settle-don't-refund allowance model, attempt reservations persisted before
  any external call, and crash-window/restart reconciliation — all exercised by
  fault tests that map 1:1 to the transition table, including adversarial
  executors reporting out-of-bounds usage. Executor-reported usage is
  bounds-checked on every outcome path, and `Resolve` validates before it
  mutates. The package shares no state with `agent`, `storage` or
  `managedtask`, and its API is not Stable-tier.
- Experimental `tierrouter` package: the routing-side sibling from issue
  #67 — three-tier (device/edge/cloud) fake providers plus an
  operation-level routing policy, as a self-contained reference
  implementation. It models the routing contract (see `tierrouter/DESIGN.md`):
  a serialized decision point that rechecks task epoch and TTL at admission
  and at every dispatch, and again when a successful call settles — a stale
  success settles the record `superseded` instead of being returned — a persisted
  decision log with a commit boundary before any provider call, guarded
  fallback with failure evidence, a local-only guard that binds regardless of
  policy preference, unknown-outcome attempts that are never auto-retried,
  and crash-window reconciliation on reopen — all exercised by fault tests
  that map 1:1 to the invariants. The package also adds an experimental
  plain-text, non-streaming `ChatRouter` for actual buffered `UnifiedAgent.Reply`
  calls with fake device/edge/cloud ChatModels. It freezes call options once,
  guards every dispatch and result admission with the original epoch/TTL,
  rejects invalid responses without fallback, and supports only process-local
  idempotent response replay. An offline example compares fixed tiers with the
  routed Agent path without claiming live-provider or hardware performance.
  Selecting another model endpoint creates no subtask envelope; the API is not
  Stable-tier.
- Experimental `embodied` package for issue #67 milestone 2A: versioned
  observations with per-tier disclosure, structured plans and skills, complete
  persisted action identities, and a simulated action gateway/controller.
  `Gateway` composes `taskenvelope` for lifecycle and recovery, revalidates
  current state before replay and recovery, and performs final local admission
  before any simulated effect. Durable controller evidence covers duplicate
  delivery, lost ACK reconciliation, partial effects and crash windows without
  blind redispatch. Plan ordering remains host-owned; no media fetching,
  hardware, real-time or exactly-once physical behavior is claimed. The
  `embodied_demo` offline example adds the milestone-2B single-device loop:
  a real buffered device Agent, edge coordination and an optional read-only
  cloud planner, bounded text-only observation projection, structured actions,
  no-cloud degradation and lost-ACK recovery. Edge-only and edge+cloud
  comparisons report request/effect evidence without performance claims.
  The embodied API now rejects nil/invalid inputs, returns explicit scope and
  world-state errors, refuses to overwrite controller finalize hooks, keeps
  recovery cancellation metadata consistent, supports honest metadata-write
  retries and rolls back failed controller admission records.

- `mcp/streamablehttp` provides a Streamable HTTP client for MCP (#55, #63),
  backed by the official `modelcontextprotocol/go-sdk` (pinned v1.8.0) — the
  repository's first protocol-class dependency. It implements the existing
  `mcp.Client` interface, so `NewMCPToolkit` and agents work unchanged, with
  automatic version negotiation across the 2026-07-28 revision and legacy
  (2025-03-26 onward) Streamable HTTP. The subpackage keeps the dependency
  opt-in; `mcp.HttpClient` remains for bare JSON-RPC POST servers.
- Experimental `classifier/openai` adapter for OpenAI Decisions: typed text/JSON
  classification, complete probability-distribution validation, single guarded
  HTTP attempts, bounded bodies and preserved failure usage. Includes examples,
  offline tests and an opt-in live contract test; images and public refusal
  answers are deferred. See the [guide](docs/openai-decisions.md) (#25).

- `UnifiedAgent.Compact` triggers context compression on demand — the
  host-side equivalent of a `/compact` command. It runs the same
  structured-summary path as automatic compression but skips the trigger
  threshold, reports whether the context actually changed, and requires
  `WithContextConfig`. Call it between replies; see
  [manual compaction](docs/tools.md#manual-compaction).

- Experimental `agent.WithContentBlockCompaction` retains recent complete tool
  exchanges inside an accumulated assistant message when they fit the estimated
  reserve target. Keeps cross-message reasoning preludes, parallel pairs, owned
  fragments and reply recovery, with the existing wholesale emergency fallback. Defaults and
  checkpoint schemas are unchanged. See the [compaction guide](docs/context-compaction.md).

- `memory.ReMeStore`: a `MemoryStore` backend talking to a self-hosted ReMe
  HTTP service (#49). `Search` maps to `/search` (TopK→`limit`,
  Threshold→`min_score`, optional `session_id` filter via
  `ReMeConfig.FilterBySession`) and `Add` to `/auto_memory` with per-call
  deadlines (30s search / 120s add defaults). ReMe answers business errors as
  HTTP 200 with `success:false`, so the envelope is parsed on every call; a
  successful add with `created=false` is normal (the server-side LLM declined
  to persist) and not an error. `List`/`Delete` return the new
  `memory.ErrStoreUnsupported` sentinel. See the
  [middleware guide](docs/middleware.md#remestore) for the security and
  indexing caveats.
- Experimental `agent.WithToolConcurrencyLimit(n)` for opt-in bounded concurrent
  tool dispatch in UnifiedAgent replies (#58). Idle workers refill in call order;
  cancellation records never-admitted calls as interrupted while retaining actual
  admitted outcomes and cleanup ownership. Defaults, interactive/unsafe barriers,
  result order and checkpoint/recovery contracts remain unchanged. See the
  [tool guide](docs/tools.md#bounded-tool-dispatch-experimental).

- Opt-in UnifiedAgent reply recovery (`agent.WithReplyRecovery`) with owned,
  versioned built-in reply-budget counters, remaining-iteration tracking and
  observable checkpoint failures via `SaveCheckpoint` and `ResumeReplyStream`.
  Legacy checkpoint writes remain schema 1; opt-in recovery writes use schema 2.
  See the [reply recovery guide](docs/reply-recovery.md).

- Experimental `evalkit.Runner.RunManagedLoad` evaluates fixed/rules/classifier
  execution directly through managed task entry points, preserving all planned
  outcomes, separate scoring, attempt kinds and incomplete costs. Includes a
  [bilingual offline comparison and opt-in live pilot](examples/managed_routing_eval/)
  with [evaluation guide](docs/managed-routing-evaluation.md). Fixtures do not
  establish live quality, savings or production qualification.

- Experimental `managedtask.Router` with a deployment registry, category-qualified
  weighted pools, optional guarded Jev/Choice classification, explicit defaults
  and fallback within shared admission/deadline/attempt limits. Includes unified
  failed-attempt accounting and an [offline routing example](examples/managed_routing/)
  with [usage guide](docs/managed-routing.md). No live quality or savings claim.

- `model.OllamaNativeChatModel` talks to a local Ollama instance through the
  native `/api/chat` endpoint instead of the OpenAI-compatible one (#28, first
  stage). It is opt-in and additive: `OllamaChatModel` is unchanged. The native
  transport can set per-request options the compatible endpoint cannot —
  `OllamaNativeConfig.NumCtx` is sent as `options.num_ctx` on every request and
  reported through `ContextSizer` (zero means server default / unknown) — and
  maps `WithThinking`/`WithThinkingDisabled` to the native `think` toggle (the
  thinking budget argument has no native counterpart and is ignored) and
  `WithResponseFormat` to `format` (`"json"` or an embedded schema object).
  Reasoning the server reports in `message.thinking` surfaces as a
  `ThinkingBlock` on both `Chat` and `ChatStream`, published before text
  within a chunk and assembled before the `TextBlock` in the final response.
  Usage comes from the final stream frame's `prompt_eval_count`/`eval_count`;
  base64 image blocks ride the native `images` field. Native tool calling is
  supported (#56): `WithTools` maps to the native `tools` field and responses
  carrying `tool_calls` surface as `ToolCallBlock` with `StopReason`
  `tool_calls` (the server reports done_reason `stop` even then, so the calls
  take priority). A server-returned call ID is kept; an empty one (older
  Ollama) falls back to a generated UUID — a deliberate difference from the
  Python adapter, which always generates client-side IDs. `tool_choice` has no
  native counterpart: its tool whitelist filters the sent tools and a
  non-default mode only logs a warning. Tool call/result blocks in history are
  replayed (arguments round-trip as JSON objects); an orphan tool result whose
  call is no longer in history is skipped. Streaming uses a new
  NDJSON transport (`internal/httpx.DoNDJSONRequest`); a stream that ends
  without a `done` frame surfaces as `ChatResponse.Error` with the partial
  content preserved.

- Experimental fixed-deployment `managedtask` text execution and opt-in
  `model.OpenAITextClient`: host authorization/projection, qualification, trusted
  context bounds, finite admission/deadlines/retries and attempt/cost uncertainty.
  Includes an [offline example](examples/managed_task/) and [guide](docs/managed-task.md).
  Ordinary Chat/Agent behavior is unchanged; the optional router reuses this boundary.

- Experimental `classifier/jev` adapter with single-attempt TypeSafe HTTP
  conversion, bounded payloads, context cancellation, preserved attempt usage
  and opt-in live protocol tests. See the [Jev guide](docs/jev.md).

- Experimental `classifier` typed Binary/Choice/Score contracts, validation,
  explicit attempt/unknown-usage reporting and offline fake, with an offline
  example and [usage guide](docs/classifier.md). This documents PR #22; Jev
  integration and model routing remain separate implementation stages.

- Typed Qdrant metadata equality/range filters, applied before topK through
  `QueryVector` and `QueryWithFilter`, with copied host-required conditions.
- Experimental `evalkit.Runner.RunLoad`: versioned task/arrival manifests,
  independent bounded scoring, retained workspaces, immutable joined outcomes
  and quality goodput. Includes offline quality/load and local Qdrant examples.

- Experimental `bench.Runner.RunOpenLoop` for finite arrival schedules, bounded
  callback concurrency, and per-arrival outcomes including rejection, timeout,
  cancellation, unfinished work, and arrivals not offered before interruption.
  Reports retain scheduled-arrival latency and remain unchanged after return.
  This supplies the first load-generation building block for RFC #11.

- `model.OllamaConfig.ContextSize` declares the Ollama server's configured
  window (`num_ctx`) so context compression measures against it (#8). It is
  reported through `ContextSizer`, is not sent to the server and defaults to
  zero (unknown, leaving the agent's 128000-token default). Python AgentScope
  defaults its Ollama `context_size` to 32768
  ([`42410af`](https://github.com/agentscope-ai/agentscope/blob/42410aff0c007f6fb1687bb749d657108ec48af5/src/agentscope/model/_ollama/_model.py));
  Go keeps zero so existing agents keep their compression thresholds. Model
  cards are not consulted, because a card's maximum is not the server's
  `num_ctx`.

- `model.ChatModelUnwrapper`, an optional interface with
  `Unwrap() ChatModel`, lets a wrapper whose calls are all served by one inner
  model expose that model (#8). `model.ResolveContextSize` resolves the inner
  model, with the caller's fallback, when the wrapper reports no window or
  model card of its own.

### Fixed

- MCP tool results carrying `structuredContent` without any text block now
  surface it as a JSON text block in `ToolResponse` instead of dropping it, on
  both the stdio/HTTP JSON-RPC clients and the Streamable HTTP client. Results
  that already include a text block are unchanged, matching upstream AgentScope
  (agentscope-ai/agentscope#3389).
- App session cancellation now signals active ordinary and streaming chats as
  well as registered background tasks (#48). Session admission stays exclusive
  until accepted Agent cores finish after cancellation, including synchronous
  tool cleanup; late middleware cannot start work after request cleanup. Parent
  request cancellation and deadlines remain effective. Background cancellation
  updates task state under a write lock and invokes cancel callbacks outside it.

- Skill frontmatter parsing recognizes closing `---` only on an unindented
  delimiter line, preserving inline hyphens and YAML block-scalar content so
  added skills remain discoverable and removable.
- Skill hub installs accept standard tar root directory entries (`.` and `./`)
  while preserving rejection of unsafe archive paths and root files or links.
- **Streaming behavior change (#17):** `UnifiedAgent.ReplyStream` now forwards
  provider thinking/text deltas before the model completes, for ordinary rounds
  and forced finalization without middleware. `Reply` drains the same path and
  propagates terminal reply errors. `agent.WithModelStreaming(false)` restores
  buffered calls; existing middleware chains stay buffered to preserve filtering.
  Established streams are not retried, incomplete tool calls are not committed,
  and final content/usage are not emitted twice.
- OpenAI-compatible streams reject malformed chunks and EOF without a completion
  marker, and preserve cache-read usage. Gemini streams retain final tool calls
  and reject missing/unsuccessful completion; Anthropic streams preserve stop
  reasons so truncated generation cannot be mistaken for completed tool input.

- Synchronous agent replies propagate cancellation and select only the current
  reply; retries and fallback stop after cancellation in both execution entries.
- Qdrant ingestion no longer panics by passing `[]float32` vectors as payload
  metadata. It validates vectors, stores them in the native vector field and
  returns unsupported metadata errors before submitting a batch.
- Evaluation rejects failed, partial, canceled or incomplete replies before
  scoring, preserves multi-turn usage, and waits for tool completion before
  workspace cleanup.
- Tool-result requests retain all text and bounded media placeholders; token
  estimates include later tool text. Responses retains native tool images.
- Toolkit registration copies caller slices. Grep sorts by path and keeps its
  per-file limit independent of pagination. Text chunking drops blank windows.
- Embedding file caches skip individually oversized writes without evicting valid
  entries, handle size-limit overflow, and atomically replace accepted JSON files.
  Skipped same-key writes intentionally preserve the old value.

- CI fuzz smoke uses execution-count budgets to avoid spurious Go 1.25 deadline
  failures, with a separate 10-minute timeout for the combined fuzz step.
- OpenAI-compatible chat formatting preserves assistant tool calls, every tool
  result and subsequent replies in merged agent history (#7). This fixes requests
  that contained a tool result without its preceding assistant `tool_calls`.
- Multi-agent formatting keeps sender attribution after message expansion and
  preserves message boundaries carrying tool calls, reasoning or media.
- `model.WithMaxTokens` now reaches Ollama, DashScope, DeepSeek, Moonshot and
  xAI as `max_tokens` (#8). The shared OpenAI-compatible request struct had no
  JSON tag on the field, so those five adapters sent a supplied limit as
  `"MaxTokens":<value>`, a key no server reads, and every request from the
  family (OpenAI included) carried a stray `"MaxTokens":null` when no limit was
  set. The `providercontract` wall now decodes the captured request and checks
  the max-tokens value at the provider's wire path on both `Chat` and
  `ChatStream` for providers with `MaxTokensKey` configured (Anthropic
  deliberately skips it: its adapter does not apply the per-call option), and
  registers Ollama and xAI, which were missing from the wall.
- `model.ResolveContextSize` resolves a `ConnectivityAwareModel` to the smaller
  of its local and cloud models' resolved windows, independent of circuit
  state (#8). It previously reported no window, so compression used the
  128000-token default even though one cloud call can fall back to a smaller
  local model. Behavior change: when both members report windows above 128000,
  the wrapper now resolves to the smaller of them instead of 128000.
- `model.ResolveContextSize` resolves a `FallbackChatModel` to the smallest
  resolved window among all the models it may call, and context compression
  takes the smaller of the agent model's window and that of
  `agent.ModelConfig.FallbackModel` when one is set (#8). Both previously
  ignored the models tried after the first, so a request that fell back to a
  smaller model could exceed its window before compression ran.
  `FallbackChatModel.ContextSize` and `ModelName` still report the first model
  only. Behavior change: a chain can now resolve to a smaller window, because
  later members count, or to a larger one. With a `ConnectivityAwareModel` as
  its first model, a chain previously fell back to the 128000-token default
  because that wrapper implements neither `ContextSizer` nor `ModelNamer`; it
  now uses the wrapper's resolved window, which can exceed 128000 when both of
  its models report larger windows.
- Ollama thinking models no longer lose their reasoning (#8). Ollama returns it
  in a string `reasoning` field (0.11 and later; thinking is on by default for
  models such as `qwen3` from 0.12.4), which the shared OpenAI-compatible parser
  ignored. `Chat` and `ChatStream` now read that field as thinking when
  `reasoning_content` is empty; non-string `reasoning` values are ignored
  instead of failing the response. The parser is shared, so other
  OpenAI-compatible servers that send a string `reasoning` (not tested here)
  also yield thinking. Within one stream chunk, thinking is now published before
  text, matching the final response. Thinking blocks count toward the agent's
  token estimate, so compression can start earlier; they are not sent back to
  the server.
- `model.WithSeed` now reaches Ollama as `seed` on `Chat` and `ChatStream`
  (#8); it was the only OpenAI-compatible adapter that dropped it.
- A negative `agent.ContextConfig.ContextSize` is now treated like 0 and
  resolves the window from the model. It previously bypassed that check: the
  compression threshold and reserve became zero or negative, so every round
  summarized the whole context, including in-flight tool calls, and cleared
  it, and an empty context reported a non-positive threshold error.
- `resilience.Wrap` with a circuit breaker or rate limiter now reports the
  window of the model it wraps to `model.ResolveContextSize`, through
  `model.ChatModelUnwrapper` (#8). It previously resolved to the caller's
  fallback, the 128000-token default in compression, so a wrapped local model
  with a smaller window could overflow before compression ran. Behavior change:
  a model that implements `Unwrap() model.ChatModel` and reports no window or
  model card of its own now resolves to its inner model's window, which can
  exceed 128000. A `ConnectivityAwareModel` or `FallbackChatModel` with such a
  member, and compression with such a `ModelConfig.FallbackModel`, can therefore
  resolve to a smaller or larger window. Calling the unwrapped model directly
  bypasses the circuit breaker and rate limiter.
- Tool response `Metadata` (for example the Edit/Write unified diff or a custom
  tool's audit payload) is now preserved on the persisted `ToolResultBlock` and
  the `tool_result_end` event for normal, streaming and concurrent-batch tool
  executions. Streaming tools keep the last non-nil chunk metadata, matching
  `tool.CollectStream`, so a payload sent before the final chunk is not dropped.
  Previously `emitToolResultWithExtra` emitted metadata on the event but dropped
  it from the returned `toolOutcome`, so `executeAndRecord` saved a result block
  with a nil `Metadata` field. `executeStreamingTool` never set metadata on the
  end event or the returned `toolOutcome`. The concurrent path also failed to
  forward metadata to the end event. Consumers that rebuild history from the
  event stream and the model both now see the same metadata.

## [v2.0.11] - 2026-09-19

### Added

- Opt-in `tool.AskUserTool()` with typed questions and answers, semantic input
  validation and successful external-result validation. Hosts collect responses
  through `UnifiedAgent.ReplyStream` and `SubmitExternalResult`; a permission
  context is required. The offline `examples/ask_user` uses a simulated model
  and answer. The stock console and loop runner do not supply an AskUser UI.
- Optional `tool.InputValidator` and `tool.ExternalResultValidator` interfaces,
  without changing the required `Tool` interface. AskUser rejects mismatched,
  duplicate or missing answers; invalid successful results become error results.

### Fixed

- External tool metadata now survives recorded agent state, terminal events and
  message reconstruction. Multi-block external output retains all text and data
  in state, including on checkpoint resume; supported events keep their order.
- Restored submitted calls now check the current active external tool, input and
  permissions before handoff. A missing, inactive or no-longer-external tool
  produces an error result rather than prompting for permission or running locally.
- Anthropic/Gemini formatters omit empty text and hints while preserving supported
  hint media, nonempty whitespace and sender attribution after filtering. Gemini
  request construction also filters empty ordinary/system text before joining it.
  This does not add general multimodal hints to the Gemini model adapter.
- `console.Launch` returns caller cancellation/deadline errors at the input prompt,
  during confirmation and while consuming a reply, without waiting for the event
  producer to close. SIGINT during a reply still interrupts only that reply.

### Changed — repository and module path move

- **BREAKING (import path):** the repository and module moved from
  `github.com/alanfokco/agentscope-go/v2` to
  `github.com/agentscope-ai/agentscope-go/v2`. `v2.0.11` is the first tag declaring
  the new module path; `v2.0.4`–`v2.0.10` declare the former path.
- Change imports from `github.com/alanfokco/agentscope-go/v2/pkg/agentscope/...`
  to `github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/...`, then run:

  ```bash
  go get github.com/agentscope-ai/agentscope-go/v2@v2.0.11
  go mod tidy
  ```

  The path rename itself is mechanical. This release also changes behavior as
  listed above; see [STABILITY.md](STABILITY.md#v2011-behavior-and-compatibility).
  Avoid mixing old-path and new-path packages: their Go types are distinct.
- Deleted old-path tags `v2.1.0` and `v2.1.1` remain available from the Go proxy
  and can outrank `v2.0.x` for `@latest`. The existing retractions cannot correct
  that from the new module path. Consumers staying on the old path should pin
  a real tag such as `v2.0.10`; consumers migrating should use the new path above.

### Changed — documentation and contribution checks

- Reorganize the English and Spanish READMEs, installation and examples guides,
  contributor instructions and architecture map. Document the AskUser host
  contract, validation and current implementation limits.
- Add a library coverage gate, PR checklist and reproducible local coverage
  commands. Raise the initial 65.0% floor to 66.5% in CI, Makefile and contributor
  instructions; examples remain outside the library coverage measurement.
  Expand package-local stream reconstruction tests and print package coverage
  in CI, retaining coverage profiles for diagnosing platform differences.
- Correct release history: entries already present in the `v2.0.10` tag are
  grouped under that version below instead of remaining under `[Unreleased]`.

Upstream references, selected ports and deferred capabilities are recorded in
[the v2.0.11 design](docs/design/upstream-sync-v2.0.11.md).

## [v2.0.10] - 2026-09-09

### Added — upstream sync batch (Python 8/14–9/7 window)

Nineteen upstream PRs ported. The rest were triaged as not applicable or
deferred; `STABILITY.md` records the reason for each under "Deliberately not
ported".

- **Real cron scheduling** (`app/cron.go`, #2442): five-field cron with steps,
  ranges, comma lists, month and day names, and the `@` aliases is parsed and
  validated before a schedule is persisted. `POST /api/schedule` rejects an
  invalid or never-firing expression with HTTP 400 through the typed
  `*CronValidationError`. Previously every unrecognized expression, including
  standard cron such as `0 9 * * *`, was folded into an hourly interval and
  recorded as active. API note: the endpoint used to answer 201 for any string,
  so expressions it accepted and the new parser rejects now answer 400. That
  covers six-field and other Quartz forms (`0 0 9 * * *`, `?`, `L`, `W`, `#`),
  `@every_*` values outside `5m`/`10m`/`30m`/`1h`/`12h`, `@reboot`, and any
  string that is not five fields
- **`schedule.TaskRemover`**: optional `Scheduler` capability for dropping a
  task entry that has already fired. `InMemoryScheduler` implements it. A cron
  chain re-arms by scheduling a fresh one-shot task per fire, so without a
  removal path a per-minute schedule accumulated one dead map entry and one
  `context.CancelFunc` per fire for the life of the process
- **`workspace.ExecPathResolver`**: optional capability returning the path
  spelling a backend's `Execute` resolves, so `ToolBackend.StatFile` measures
  the same file `ReadFile` read. `DockerWorkspace`, `DaytonaWorkspace` and
  `AppleContainerWorkspace` implement it and return an absolute in-sandbox path.
  LocalWorkspace, K8s, E2B, OpenSandbox and bubblewrap do not implement it: their
  `Execute` uses the caller-relative path, and bubblewrap binds its host root to
  `/`
- **`tool.BackendStatter`**: optional `Backend` capability (`StatFile`) letting
  the read cache judge freshness against the backend's own filesystem instead of
  the host's (#2092). `workspace.ToolBackend` implements it with POSIX `stat`,
  trying the GNU `-c %Y` and BSD/busybox `-f %m` forms, behind a path
  containment check
- **Read returns images** (`tool`, #2114): `.png .jpg .jpeg .gif .webp .bmp
  .tiff .tif .ico` come back as base64 `DataBlock`s on both the host and backend
  paths, preceded by a text placeholder such as `[shot.png: image/png, 12345
  bytes]` so consumers that only read text still get a meaningful result. New
  `tool.MaxInlineImageBytes` (256 KB): above it the image is reported as text
  rather than inlined, because the token estimator decodes base64 back to raw
  bytes and divides by four, making an inlined image cost roughly fileSize/4
  tokens. PDF page rendering is not ported; it needs a rasterizer dependency
- **Agent-driven compression** (`tool.NewCompressContextTool`,
  `agent.WithAgentDrivenCompression`, #2143): registers a `compress_context`
  tool the model can call itself
- **`ContextConfig.MaxImageNum`** (#2362): the oldest context images beyond the
  limit are replaced with text reminders before token counting. URL-backed
  images keep a pointer
- **`ContextConfig.AgentDrivenTriggerRatio`**: the threshold at which the
  model-invoked `compress_context` may compress. Defaults to `TriggerRatio/2`
  and is clamped to at most `TriggerRatio`. At the automatic threshold the agent
  would always compress first and the model could never trigger the tool
- **`rag.LLMReranker`** (`NewLLMReranker`, #1975): a `Reranker` over any
  `ChatModel` using structured-output judging, with a per-(query, document)
  score cache. Options are `WithLLMRerankerDocChars` (truncates by rune, so a
  multi-byte character is never split), `WithLLMRerankerCacheMax`,
  `WithLLMRerankerPrompt`, and `WithLLMRerankerPromptRunes`, which bounds the
  whole judge prompt by shrinking the per-document budget rather than dropping
  candidates (a dropped candidate scores 0 and sinks in the ranking)
- **`rag.Document.Score`** (#2486): retrieval relevance, normalized so higher
  means more relevant across Elasticsearch, Qdrant, MongoDB and Milvus. Milvus
  L2 distance is negated, so callers that negated it themselves must stop.
  `RerankedIndex` overwrites the field with the rerank score
- **`ChunkConfig.Unit` and `Validate()`** (`rag/parser`, #2083 core): explicit
  `ChunkUnitChars` / `ChunkUnitApproxTokens` so an API boundary can reject a bad
  config instead of relying on a silent fallback
- **`model.GenerateStructuredOutputWithUsage`** (#2433): accumulates usage
  across structured-output strategy attempts. Compression usage is recorded and
  emitted as a model-call-end event so budgets and cost tracking include it
- **`permission.Context.TargetShell`, `Engine.CheckPermissionInContext`,
  `tool.BackendPermissionContext`** (#2366 residual): shell-specific permission
  checks follow the execution backend, so host-detected PowerShell patterns no
  longer misfire on POSIX containers
- **`tool_result_data_delta` emission**: an image tool result is now also emitted
  as an event between the text delta and `tool_result_end`, so a consumer
  rebuilding a message from the stream alone (`Msg.AppendEvent`: channel
  gateways, console renderer, replay tapes) matches the agent's own context. The
  event type and merge path already existed; nothing produced them
- **`SchedulerManager.Update`**: mutates a record under its entry lock and
  returns a copy. `Get` and `List` now return copies, so patching their result
  has no effect
- **Deployment scheduling documentation** (`docs/deployment.md`): the HTTP
  schedule API, the accepted cron syntax, timezone behavior (expressions are
  evaluated in the process's `time.Local` and the API has no per-schedule
  timezone field, so pin `TZ` in the container), non-hour-offset and DST
  behavior, `DELETE` versus `PATCH` for stopping a schedule, and what a custom
  `Scheduler` implementation needs to know

### Changed — upstream sync batch

- `tool.NewCompressContextTool` takes a `tool.CompressFunc`
  (`func(ctx) (tool.CompressionResult, error)`). This is new in this release: the
  tool, `CompressFunc` and `CompressionResult` did not ship in any tagged
  version. The tool reports whether anything was actually summarized, and says
  so when the context was below the threshold, instead of claiming success on a
  no-op. It is `ConcurrencySafe: false` because it rewrites the shared message
  history, and returns `permission.BehaviorAllow` so an ASK-mode engine does not
  stall every model-initiated compression
- **BREAKING (behavior)** `cron_expr` is now parsed as cron. The previous parser
  recognized only `@hourly`, `@daily`, `@every_5m`, `@every_10m` and
  `@every_30m`; everything else, including `@every_1h`, `@every_12h`, `@weekly`,
  `@yearly` and any five-field expression, became an hourly interval. Recognized
  values became a `schedule.Interval` with no `RunAt`, and the in-memory
  scheduler runs an Interval task immediately, so every cron schedule also fired
  once at creation. Both halves changed. `@every_5m` created at 10:03 now fires
  at 10:05 rather than at 10:03 and then 10:08, `@every_12h` means 00:00 and
  12:00 rather than hourly, `0 9 * * *` means daily at 09:00 rather than hourly,
  and nothing fires at creation any more. Persisted schedules keep their stored
  expression and fire on the new grid; `docs/deployment.md` has the upgrade table
- **BREAKING (behavior)** `CreateScheduleRequest.RunOnce` was accepted by the API
  and read by nothing, so a schedule created with it re-armed like any other cron.
  It now fires once at the next matching slot and does not re-arm. A client already
  sending `run_once: true` therefore sees a repeating schedule become one-shot with
  no change to the request, the response, or the status code. The expression is
  still validated, since a malformed one is a client error either way. After that
  single fire the record reports `completed` and the spent task is dropped through
  `schedule.TaskRemover`; nothing marked a one-shot as finished before, so a listing
  could not tell a schedule that fires tomorrow from one that fired yesterday and
  never fires again. This also corrects the pre-existing no-`cron_expr` path, not
  only `run_once`
- **BREAKING (behavior)** `message.ToolResultBlock.Output` holds a
  `[]message.ContentBlock` when a tool returned non-text blocks, and a plain
  `string` otherwise. The field was already typed `any` and `GetOutputText()`
  already existed, so this compiles unchanged, but a bare `.(string)` assertion
  now panics on an image tool result. Read the field with `GetOutputText()` or a
  comma-ok assertion
- **BREAKING (behavior)** `SchedulerManager.Get` and `List` return copies rather
  than live pointers, because the scheduler callback rewrites `TaskID` and
  `Status` from another goroutine while HTTP handlers marshal them. Code that
  mutated the returned record now writes to a throwaway copy and sees no effect,
  with no compile error and no panic. `PATCH /api/schedule/{id}` goes through
  `Update` and answers 409 when a status transition is refused, instead of 200
  with a body that disagrees with the store
- **BREAKING (behavior)** `ReadCache.GetCache` and `GetCacheWithMtime` return
  copies. The signatures are unchanged, so nothing fails to compile, but
  mutating the returned `*ReadCacheEntry` used to change the cache and now does
  not. `removeAt` shifts elements inside the shared backing array, and the new
  `Remove` (called by Write and Edit) made the previously returned internal
  pointer race under concurrent tool batches
- **BREAKING (behavior)** schedule status is one-way. Pausing, completing,
  failing or blanking the status stops the re-arm chain, and `Update` refuses to
  set `active` again from any non-active status, including an empty one, so two
  PATCH calls cannot reopen the path. Only a record that is active has an armed
  task behind it. Resuming means creating a new schedule. Sibling fields in the
  same patch are still applied
- **Tracing finish reasons** (#2450) are marshaled with `encoding/json`, because
  a provider `StopReason` containing a quote produced an invalid attribute value.
  The three failure shapes are now distinguishable: a canceled context reports
  `interrupted`, a transport or handler failure reports `error`, and a partial
  reply reported through `ChatResponse.Error` reports `incomplete`. All three
  previously reported `interrupted`. Dashboard note: an alert filtering on
  `interrupted` will see fewer hits and should match all three
- **OpenAI Responses streaming** (#2426) emits blocks in the same order as the
  non-streaming path: reasoning, then text, then tool calls. Replay follows block
  order, and emitting text first replayed a reasoning item with nothing after it,
  which is what #2426 exists to prevent. Tool calls keep the order the API
  produced them in rather than map order. An empty replayable reasoning item is
  skipped rather than sent as `{}`, and a turn whose blocks the API cannot carry
  is emitted as an explicit placeholder instead of being dropped
- **Schema-guided argument coercion** (`jsonx`, #2496) runs on every tool call,
  not only when JSON parsing fails. Internal note: `jsonx.CoerceToSchema`
  returns the coerced map and is copy-on-write, so it never rewrites the caller's
  map, nested maps or slices. `internal/` carries no compatibility guarantee (see
  `STABILITY.md`), so this is not a consumer-facing break
- **Backend reads consult the cache.** A backend that does not implement
  `BackendStatter` caches nothing, because a host `os.Stat` of a
  workspace-relative path is meaningless or matches an unrelated host file. A
  stat round-trip costs at most one exec per read: one on a miss to obtain the
  mtime the entry is cached with, one on a hit to validate it
- **Compression splitting** never sweeps an unfinished tool call into the
  summarized portion and never leaves a call on the opposite side from its own
  result (`pullSplitBackForToolPairs`, iterated to a fixpoint after
  `adjustSplitForToolPairs`). Both repairs move the split backward, because
  moving it forward can drag an in-flight call into the summary
- **`limitContextImages` is copy-on-write.** `state.Context` shares its `*Msg`
  pointers and nested tool-result block lists with snapshots handed out earlier
  under the lock and read afterwards
- **`RepetitionBreakerMiddleware`** (#1816) gained an independent error-streak
  dimension. Error-state responses no longer count as successes
- **xAI usage** (#2461) adds `completion_tokens_details.reasoning_tokens` for xAI
  only. The shared OpenAI-family parse path is untouched, so other providers
  cannot double-bill
- **Gemini schemas** (#2437): nullable type arrays such as `["string","null"]`
  are sanitized and multi-type arrays become `anyOf`. A combination that cannot
  be sanitized is left for the API to reject rather than dropped
- **`approxTokenChars` documentation corrected** (documentation only; chunking
  behavior is unchanged): four characters per token under-counts CJK, where one
  token is roughly one to one-and-a-half characters, so a chunk sized in
  `approx_tokens` comes out larger in real tokens than configured. The previous
  comment claimed the opposite
- **`.gitignore`** covers root-level example executables, since
  `go build ./examples/<name>` writes a binary of about 20 MB into the current
  directory, and the internal planning and review documents

### Fixed — upstream sync batch

Two kinds of fix appear below. The first group corrects behavior that shipped in
`v2.0.9` or earlier. The second group corrects defects this batch introduced and
adversarial review caught before the commit; those never shipped, and are recorded
because they explain the shape of the new code.

**Shipped in `v2.0.9` or earlier**

- **Anthropic mid-stream `error` events were skipped.** They arrive inside an
  otherwise successful HTTP 200 stream, so the only visible symptom was the
  misleading "stream ended without message_stop (truncated)". They are now parsed
  into `ChatResponse.Error`, and the agent reply loop reads that field, logging a
  warning and emitting a `model_partial_response` event. Nothing outside tracing
  read it before, so a truncated reply was indistinguishable from a complete one
- **OpenAI Responses streams that ended cleanly without `response.completed` were
  silent**: `Error` was only set on a scanner failure. Same class as #2350
- **`exceed_max_iters` was emitted on a successfully finished last iteration.**
  It is now emitted only when the reply ran out of budget
- **Agentic-memory default instructions** no longer carry the malformed
  `</search>` tag (#2513)
- **`WakeupDispatcher.Wakeup`** sends under the registry lock, closing a
  send-on-closed-channel race with `Unregister` (#2476 class)

**Introduced by this batch, fixed before the commit**

- **Cron would have been unusable in every timezone whose UTC offset is not a whole hour.**
  `next()` advanced with `time.Truncate`, which aligns to absolute UTC
  boundaries, so in Asia/Kolkata (+5:30), Asia/Tehran (+3:30), Asia/Yangon
  (+6:30), Australia/Darwin (+9:30), America/St_Johns (-3:30) and Asia/Kathmandu
  (+5:45) an hour boundary landed on local HH:30 and no expression could match.
  Schedule creation would have returned HTTP 400 for all of them. It now rebuilds from local
  calendar fields with `time.Date`. The test suite and CI both ran on whole-hour
  offsets and every test used `time.Local`, so nothing caught it
- **`next()` could have spun forever on a DST fall-back day.** `time.Date` resolves an
  ambiguous local hour to its first occurrence, so rebuilding hour+1 at 01:00 EST
  returned 01:00 EST again. Every step now carries an absolute-time fallback
- **`next()` could have returned a time in the past** on a fall-back day, because
  rebuilding from local fields can move backward by the offset span. It now steps
  until strictly after, so `Create` cannot hand the scheduler an already-due
  `RunAt`
- **A valid leap-day expression would have been rejected.** `0 0 29 2 *` fires at most once
  every four years and the first cut of the scan window was one year, so it was refused as never
  firing. The window is now eight years, which also covers the gap around a
  century year that is not a leap year: from 2097 the next 29 February is 2104
- **Canceling a schedule could have left it running.** A `Cancel` landing while a
  re-arm was in flight canceled only the task it had already seen, so the freshly
  armed one survived and ran one more chat after the user canceled. Re-arm and
  cancel are now serialized on a per-record lock with a re-arm sequence number,
  and the callback cancels a task armed during the race. The record is also
  published before `Schedule`, so a scheduler that runs the callback
  synchronously can no longer make the first fire see no record and degrade a
  cron to a one-shot
- **`PATCH /api/schedule/{id}` would have had no effect.** Making `Get` return
  copies without updating the handler left it mutating a local copy and answering
  200 with a body the store never saw, which also removed the ability to pause a chain
- **`forcedFinalSummary` would have stored tool calls that never execute.**
  `tool_choice: none` is a request rather than a guarantee, and Ollama, vLLM and
  many OpenAI-compatible gateways ignore it. The stored pending calls were picked
  up by the next reply and run as ghost tool calls (#2443)
- **A typed slice would have been corrupted by argument coercion.** `ValidateInput` accepts
  `[]string`, `[]float64` and `[]int` as arrays and Go callers pass those
  directly, but the coercion branch only type-asserted `[]any`, so anything else
  reached the lone-value wrapper and a list of N items became a one-item list
  containing the list
- **String-to-number coercion would have accepted non-finite values.** `strconv.ParseFloat`
  parses `"NaN"`, `"Inf"` and `"1e999"`, which cannot be marshaled back to JSON.
  The float64 branch already refused them; the string branch did not
- **`ToolBackend.StatFile` would have had no path containment check.** It interpolated the
  path straight into a shell command, which would have exposed the mtime and
  existence of any reachable file had it been wired ahead of `ReadFile`

### Not ported (reasons in `STABILITY.md`)

GoalPipeline (#2428), team enhancements (#2386, #2379), the full A2AAgent
protocol (#2142, pending an SDK decision), the workspace prewarm pool (#1755,
needs isolation-policy and storage/lifecycle prerequisites), MCP SSE transport
(#2311), and the channel and app Phase E items. Mid-stream failover is also
still unimplemented: `FallbackChatModel` fails over on stream setup errors only,
so a truncated stream is reported but not retried.

### Changed — evaluator-followup hardening (Phase 3 cleanup)
- **`skill.ErrInvalidInput` sentinel**: `Store.Add` validation failures
  (missing name / instructions) are typed; the add route maps them to 400
  via `errors.Is` instead of string matching; escaping `agent_id` now has
  HTTP-level 400 coverage on all skill routes
- **`skill.Store` YAML rendering escapes all C0 controls** (`\u00XX`),
  not just `\n`/`\r`/`\t` — a description with raw controls can no
  longer produce unparseable frontmatter
- **`memory.FileStore` atomic load**: an unreadable stream (e.g. an
  over-long line) fails the whole load and commits nothing instead of
  leaving partial data; multi-instance sharing caveat documented on the
  type
- **`workspace.ErrPathEscape` sentinel**: `LocalWorkspace` and
  `BubblewrapWorkspace` containment failures are typed; artifact-route
  status mapping uses `errors.Is`; `BubblewrapWorkspace` containment also
  became separator-aware (same sibling-prefix class as the Local fix)
- **`app.WorkspaceInfoResponse` gains `workspace_id`** (additive; the
  historical `session_id` field still carries the workspace ID)
- **`WorkspaceManager` does workspace creation outside the manager lock**
  (concurrent creators of the same ID adopt one instance); covered by a
  20-goroutine `-race` test
- **`hub` client-name sanitization collapses invalid-character runs**
  (exact Python `re.sub` parity: `a..b` → `a-b`)

### Added — workspace sharing + artifacts (Phase 3)
- **Workspace sharing** (Python #1951 semantics): `WorkspaceManager` now
  tracks session↔workspace bindings with refcounts — `GetOrCreate` binds a
  session to a private workspace named after itself, `Share` rebinds it
  onto a named workspace other sessions can join (workspace IDs validated
  against escaping), `BoundWorkspaceID` / `GetByID` / `RefCount` expose
  the binding state, and a workspace is released from memory when its
  last session unbinds (files persist on disk; the next reference
  recreates it over the same directory). The `workspace.Workspace`
  interface is unchanged — sharing lives entirely in the manager layer
- **Artifact endpoints** (Python #2187): `POST /api/workspace/share`
  binds a session onto a shared workspace; `GET /api/workspace/{id}/list_dir`
  and `GET /api/workspace/{id}/read_file` give read-only artifact access
  to live workspaces (workspace jail enforced; size checked through the
  directory listing BEFORE content is read — 10 MiB cap, `413` above;
  `nosniff` on responses)
- **`LocalWorkspace` path containment hardened**: the jail check is now
  separator-aware — the previous bare prefix match admitted sibling
  directories (`/tmp/ws123/...` passed for base `/tmp/ws1`), a hole the
  new HTTP-exposed artifact endpoints would have surfaced — and
  symlink-aware: contained paths are resolved through their links (and
  the nearest existing ancestor for not-yet-created targets) and
  re-checked, so a link planted inside the workspace cannot serve or
  receive content outside it; both covered by regression tests

### Added — agentic memory (Phase 3)
- **`memory.FileStore`**: the file-based long-term memory store completing
  the InMemory / Mem0 / Vector / File store set — memories persist as JSON
  Lines (`memories.jsonl`) under a directory (workspace-friendly);
  crash-tolerant loading (a torn final line is skipped), atomic rewrite on
  delete, append-friendly adds, and the same keyword search semantics as
  `InMemoryStore`
- **`memory.AgenticMemoryMiddleware`**: file-backed long-term memory where
  the LLM decides when and what to save (port of Python's
  AgenticMemoryMiddleware, #2263) — keeps a workspace-local Markdown memory
  store (`<workdir>/Memory/MEMORY.md`, directory configurable) and injects
  the Auto-Memory instructions (faithful port of the Python text,
  `{memory_dir}` substituted) plus a token-budgeted `MEMORY.md` snapshot
  (default 4000 tokens; `<<<TRUNCATED>>>` with a Read-offset reminder on
  overflow, empty-store placeholder otherwise) into the system prompt; the
  agent maintains the store with its regular file tools. Deliberate delta:
  the asynchronous LLM-driven relevance retrieval is not ported yet — the
  selection text is kept as `DefaultAgenticRetrievalInstructions` for the
  future port
- **`app.WorkspaceAgentFactory`**: optional workspace-aware agent factory
  (`AppConfig.WorkspaceAgentFactory`, requires `WorkspaceDir`) that hands
  the session's workspace to the factory when creating session agents —
  parity with Python's workspace-aware agent middleware factories, enabling
  per-session filesystem-backed middleware such as agentic memory

### Added — workspace skill isolation (Phase 3)
- **`skill.Store`**: per-agent skill partitions under a workspace
  (`skills/<agent_id>/<skill-dir>/SKILL.md`, Python #2283 semantics) —
  first access equips a partition from the `skills/.seed` template
  exactly once (the partition's existence is the marker, so a deleted
  seed skill stays deleted), idempotent migration of the pre-partition
  layout into the seed, content-based `Add` and directory-copy `AddDir`,
  `Remove` by skill name, `PurgeAgent`; agent IDs are validated against
  partition escaping (leading dots, separators), and only
  `<partition>/<dir>/SKILL.md` counts as a skill
- **`skill.SkillManager` agent partitions**: `RegisterForAgent` /
  `GetForAgent` / `ListForAgent` / `PurgeAgent` /
  `LoadAgentFromStore` / `FormatInstructionsForAgent` alongside the
  unchanged global registry; `skill.FilterByName` for session skill
  selection
- **Workspace skill routes implemented** (previously stubs):
  `GET/POST/DELETE /api/workspace/skill` now read and write the
  session's workspace partition (`session_id` + optional `agent_id`
  query parameters); `SessionRecord`/`SessionResponse` carry
  `active_skills` (settable via `SetActiveSkills` and the session PATCH
  route) so agent factories can assemble per-session toolkits

### Added — hub built-in sources (Phase 3)
- **`hub.GitHubMCPRegistry`**: GitHub's public MCP registry
  (`api.mcp.github.com`, `GET /v0/servers`) as a `hub.Hub` source —
  cursor pagination, client-side query filter (the registry has no
  search parameter), cards mapped from remote or package entries with
  sanitized model-safe names. Stdio commands follow the registry's
  `runtime_hint` (`npx`/`uvx`/`uv`/`docker`) with per-runtime arguments
  and `name@version` pinning for npx (Python `_RUNTIMES` parity);
  remote entries carry their auth headers, with `{TOKEN}` placeholders
  rewritten to `${TOKEN}` and registered as required install inputs.
  `Install` atomically writes the MCP client config as
  `<client-name>.json` (`{"<client-name>": <config>}`) preserving the
  install-input surface: `${KEY}` placeholders plus per-input specs
  (description / is_required / is_secret) embedded under `inputs`
  (Python #2230 semantics). Deliberate shape divergence from
  `MCPHub.Install`, which persists the upstream registry's raw body as
  `<cardID>.json` — each hub writes its own upstream's native install
  shape. Optional token only raises rate limits
- **`hub.ClawHub`**: the ClawHub skill registry (`clawhub.ai`) as a
  `hub.Hub` source — catalog (`/api/v1/skills`, cursor-paginated) or
  search (`/api/v1/search`, single page), owner-scoped card IDs
  (`owner/slug` whenever the record names an owner, because slugs are
  not unique — Python #2214). `Install` validates the slug against a
  safe charset, downloads and unpacks the ZIP archive into
  `<targetDir>/<slug>/` with zip-slip protection plus zip-bomb
  defense (64 MiB per-file and 512 MiB aggregate extraction caps,
  truncation detected rather than silently applied), and removes a
  freshly created destination directory when unpacking fails

### Added — reply lifecycle semantics (Phase 3)
- **`ReplyEndEvent` parity**: `FinishedReason` (completed / interrupted /
  exceed_max_iters / error) plus structured `Error` (`types.ReplyErrorInfo`,
  classified authentication/permission/rate_limit/invalid_request/upstream/
  connection/internal/setup/unknown); `NewReplyEndEventWithReason` /
  `NewReplyEndEventWithError` constructors; model-call failures now end the
  reply with reason `error` instead of a bare end (classified into
  rate_limit / connection / invalid_request / upstream / unknown);
  iteration exhaustion ends with reason `exceed_max_iters`
- **Swallowable `ReplyEndEvent`** (port of Python #2322): an `OnReply`
  middleware that receives a completed reply's `ReplyEndEvent` without
  forwarding it forces another reasoning-acting round (the iteration
  counter restarts, unblocking a swallowed exceed-max-iters end);
  interrupted ends cannot be swallowed; a busy-loop guard ends the reply
  when end events keep getting swallowed without any reasoning/acting in
  between. Middleware must forward `CustomEvent` values named
  `agentscope.*` (internal round-boundary sentinels)
- Console renderer prints error/interrupted ends; `Launch` no longer
  double-notices interruptions; DingTalk channel surfaces reply errors

### Added — channels (Phase 2, DingTalk first)
- **`channel` package**: `Channel` interface + normalised `Event` /
  `ConfirmationEvent` inbound types, `Capability`, connection `Status`,
  and `SplitText` line-aware message splitting; `Gateway` orchestrates
  inbound events — per-chat session agents, one reply at a time with
  drop-with-notice for concurrent messages, reply event streams tee'd to
  the channel's `SendResponse`, and tool-call confirmation round-trips:
  text-mode answers (y/n/a plus common Chinese equivalents) apply to all
  parked calls, while native confirmation UIs deliver
  `ConfirmationEvent`s answered per call; optional `Notifier` for
  housekeeping notices
- **`channel/dingtalk` package**: DingTalk enterprise robot channel over
  the official Stream SDK (long-lived inbound connection, no public
  endpoint); replies and confirm prompts sent as Markdown through the
  per-message session webhook (expiry-checked); group chats answered
  only when @-mentioned by default (`ReplyWithoutAt` to change); v1
  scope: text/Markdown + text-mode confirmations — AI-card streaming,
  media, and user search not ported yet (`examples/dingtalk_channel`)

### Added — console (Phase 1)
- **`console` package** (port of Python agentscope's `console` module):
  `console.Renderer` turns an agent event stream into line-based terminal
  output (three verbosity levels, tool-result truncation, HITL notices,
  token usage, auto-detected ANSI color honoring `NO_COLOR`) and exposes
  the accumulated reply via `LastMsg`; `console.Launch` is an interactive
  chat loop bound to one agent — stdin prompt, streamed rendering,
  tool-call confirmation (`y`/`N`/`a`, where `a` accepts suggested
  permission rules), Ctrl+C interrupts the current reply at the stream or
  the confirmation prompt and exits at the input prompt, `exit`/`quit`/
  Ctrl+D to leave. Interruption is context cancellation; confirmations
  are submitted out-of-band via `SubmitUserConfirm` while the reply
  stream stays open (`examples/console`)

### Added — harness engineering batch
- **Flight recorder** (`replay/`): `NewRecorder` gains `WithRingLimit`,
  `WithRecordSizeLimit` (oversized inputs stored as summaries),
  `WithDumpOnError` (atomic `flight-<reply_id>-<unixnano>.jsonl` on failed
  replies, tape + event tail) and `WithRedactor`; `Entry` gains `reply_id` and
  `usage` fields (additive JSON)
- **Run correlation**: reply IDs flow from the agent through MiddleContext
  into recorders and audit entries (`audit.Entry.reply_id`), and into
  tracing spans via the new optional `tracing.LateAttributer` extension
- **`event/streamcheck`**: single implementation of event-stream invariants
  (reply/block/tool-call/tool-result pairing, no orphan deltas); `agenttest`
  delegates to it, and `middleware.NewStreamValidator` offers opt-in runtime
  validation for development
- **Provider contract wall** (`providercontract/`, test-only): usage
  accounting, streaming lifecycle (exactly one IsLast), truncation-error
  surfacing, ctx-cancel stops, error taxonomy (429 retryable / 401 not),
  and thinking wire formats — harnesses for openai, anthropic, dashscope,
  gemini, deepseek, moonshot
- **Golden replay seeds** (`agent/testdata/golden/`): multi-tool batch,
  HITL park/resume, external tool, compression summary; randomized
  ids/timestamps normalized; regenerate with `-golden-update`
- **Repetition breaker** (`middleware.NewRepetitionBreaker`): detects
  identical successful tool-call spins (name+input hash; failed calls reset the
  success streak — superseded within this same unreleased cycle by the
  independent error-streak dimension in the "upstream sync batch" section
  above), injects a change-strategy reminder at threshold, and past the
  threshold the typed `ErrToolRepetition` replaces the tool result (the
  over-threshold call itself still executes — side effects cannot be
  un-run — but its actual result is discarded and the model sees the
  error). Streaks are keyed per reply, so concurrent replies on one agent
  do not reset each other. Allowlist exempts read-only/idempotent tools.
  Spins whose inputs vary by timestamps/random values are out of scope
- **Reply watchdog** (`middleware.NewReplyWatchdog`): wall-clock and idle
  timeouts cancel stalled replies
- **Evaluation kit** (`replay/evalkit/`): YAML task suites with fixtures
  and budgets, a runner with pinned sampling (default temperature 0),
  scorers (contains / json_field / text_contains / trajectory / budget /
  LLM judge with result caching), multi-turn tasks, Markdown suite reports,
  and A/B `Compare` reports (flips + token deltas + verdict)
- **Cost governance**: `model.ResolvePrice` pricing overlay (`SetPrice`
  overrides win; kept separate from upstream card sync), `CostLedger` +
  `CostTrackingMiddleware` cross-session aggregation (session-safe query
  API; low-cardinality labels only for metrics), and
  `ReplyCostBudgetMiddleware` (80% soft warning hint + hard stop with
  `ErrBudgetExceeded`)
- **Run logs**: `middleware.NewRunJSONL` (with redactor hook) writes the
  full event stream + middleware-routed model-call records as JSONL
  (compression summary calls bypass middleware and are not recorded); `replay.ParseRunLog` /
  `DiffRunLogs` align two runs by LCS over event types;
  `examples/replayview` terminal viewer
- **Fault injection** (`agenttest/faults/`): deterministic model-error /
  tool-failure / latency injection for resilience chaos testing
- **Crash recovery**: `agent.WithStateSaver` auto-checkpoints at tool-batch
  boundaries and park points; `AgentState` gains `schema_version`;
  `agent.LoadCheckpoint` loads resumable state (rejects newer schemas);
  resumed replies re-emit `RequireUserConfirmEvent` /
  `RequireExternalExecutionEvent` for pending calls and wait again.
  Contract: a crash mid-batch resumes by re-executing the whole batch
  (side effects are not exactly-once across crashes)
- **Bench v2**: `Battery` + `Baseline` save/load + `CheckBaseline`
  regression detection (p95 latency with fractional-ms precision + success
  rate, 10% slack)
- **`model.WithSeed`**: sampling seed pass-through for the OpenAI-family
  providers (evaluation determinism)

### Changed
- Resumed conversations with pending ASKING calls are detected even when a
  fresh user input follows the restored assistant message; a confirmed call
  is executed inline through the normal acting path so resumed HITL work
  actually runs. Batch confirmations AND batched external execution
  results are stashed per call ID, so a single event answering several
  pending calls is never lost; the state checkpoint is refreshed right
  after resumed calls execute, so a crash just after resume cannot
  re-execute an already-executed tool. Behavior change: a
  `SubmitExternalResult` event matching no pending call no longer ends
  the wait — it is stashed, and the affected reply blocks until a
  matching result arrives or its context ends (previously it
  fast-errored with a tool-result error)

### Fixed
- Reprompted confirmations force the ALLOWED call state regardless of the
  state echoed back by the confirmer (previously an echoed asking-state
  block could loop the re-prompt forever)

## [v2.0.9] - 2026-08-26

### Added
- **Structured output strategy ladder** (`model/`): `GenerateStructuredOutput`
  now walks `forced → auto → no_think → none`; provider request-shape
  rejections and missing structured results advance the ladder, other errors
  stop it; failures wrap the typed `errors.ErrStructuredOutput` (port of
  upstream fix #2140)
- **`model.WithThinkingDisabled()`** call option + `ThinkingDisabler`
  provider interface: DashScope sends `enable_thinking=false`;
  DeepSeek/Moonshot/Anthropic send `thinking:{"type":"disabled"}`
  (upstream #2140)
- **`gen_ai.input.messages` chat-span attribute** (`middleware/tracing`):
  bounded `role: text` serialization of what the model saw (port of upstream
  fix #2391)
- **`ToolResultDataDeltaEvent.Validate()`** (`event/`): enforces exactly one
  of Data/URL (port of upstream fix #2370)

### Changed
- **Gemini usage accounting**: tool-use prompt tokens count as input, thought
  tokens as output, cached-content tokens feed cache accounting (port of
  upstream fix #2406)
- **Audio input formats**: explicit `wav|mp3|mpeg→mp3` map for `input_audio`;
  unsupported audio subtypes produce a clear `Format` error instead of being
  passed through to the API (port of upstream fix #2301). Note: the exported
  `FormatDataBlockForOpenAI`/`FormatDataBlockForDashScope` helpers keep their
  signatures and return nil for invalid audio (dropping the block); the
  `Format` paths surface the error
- **Compression trigger ratio** `0.9` is now accepted; only values above it
  fall back to the 0.8 default (port of upstream fix #2396)

### Fixed
- **OpenAI Responses streams close deterministically**: `processStream`
  honors ctx on every send; scan errors and streams ending without
  `response.completed` surface as a final `IsLast` response instead of
  ending silently (port of upstream fix #2349)
- **`ReadCache` refreshes recency on hit**: repeatedly-read files no longer
  evict first under FIFO (port of upstream fix #1811)
- **Compression falls back to truncation** when summary generation fails —
  the context is truncated to the reserve set, the previous summary is kept
  (a truncation notice substitutes an empty one) and the dropped content is
  offloaded when an offloader is configured, instead of staying wedged above
  the threshold (port of upstream fix #2140)
- **Chat SSE handler releases the session registry via defer**: a panic
  mid-handler can no longer wedge the session slot permanently

## [v2.0.8] - 2026-08-18

### Added
- **Model cards synced with the upstream AgentScope Python v2.0.6 refresh**:
  24 cards added (claude-fable-5/opus-5/sonnet-5, qwen-flash and
  qwen3.5/3.6/3.7-flash, qwen3.8-max, gemini flash-lite family,
  gemini-3.5/3.6-flash, kimi-k2.7-code(-highspeed), gpt-5.6 luna/sol/terra,
  grok-4.20 family, grok-4.5, grok-build-0.1); 48 existing cards refreshed to
  upstream values; Go-exclusive embedding cards preserved
- **`ModelCard` lenient `deprecated_at` parsing** (`UnmarshalYAML`): accepts
  RFC3339, naive ISO, space-separated, and plain-date timestamps, matching the
  upstream Python card format (previously sunset cards were silently dropped)
- **`Toolkit.HasGroup` / `IsGroupActive` / `GroupNames`** for group inspection
- **`StdioClient.Reconnect`** (`mcp/`): reconnect a closed or failed MCP
  stdio client; `Close` is now idempotent and calls on a closed client return
  a clear error (port of upstream fix #2308). `Close`/`Reconnect` stay
  responsive even while a `CallTool` is hung on an unresponsive server — the
  subprocess is killed outside the wire mutex, which unblocks the in-flight
  read
- **`platform.Command`**: build an `exec.Cmd` through the platform-detected
  shell (bash/zsh/sh on Unix; pwsh, powershell.exe, or cmd.exe on Windows)
- **`FormatDataBlockForDashScope`** (`formatter/`): DashScope audio variant —
  base64 audio wrapped in a `data:;base64,` URL (port of upstream fix #2315).
  The mpeg→mp3 format mapping lives in the shared data-block formatter and
  applies to the OpenAI path as well (its `input_audio` API only accepts
  `wav|mp3` labels)
- Regression test locking in Moonshot/OpenAI-compatible trailing usage-only
  chunk handling (upstream #2314; verified not affected)

### Changed
- **DashScope requests now use `DashScopeFormatter`**: base64 audio sent as
  data URLs (upstream fix #2315), video DataBlocks emitted as `video_url`
  parts (previously dropped), and `reasoning_content` preserved in request
  history
- **Shell execution is platform-aware**: `LocalWorkspace.Execute`,
  `workspace.LocalBackend.ExecCommand`, `tool.LocalBackend.ExecShell`, and the
  legacy shell tool run commands through `platform.Command` instead of
  hardcoded `sh -c` — Windows workspaces execute via PowerShell/cmd
  (port of upstream feature #2132). On Unix, execution now follows the
  detected shell (bash/zsh/sh): a non-POSIX `$SHELL` (fish, tcsh, xonsh, …)
  is skipped in favor of the bash→zsh→sh chain so `-c` commands keep POSIX
  semantics

### Fixed
- **ResetTools validates all group names before changing any state**: unknown
  or `basic` group names now return an error listing the invalid names and
  available groups instead of partially resetting activations; non-string
  array elements (e.g. `activate: [1]`) are rejected instead of being
  silently dropped (port of upstream fix #2302)
- **`CollectStream` preserves ERROR state**: a trailing INTERRUPTED/DENIED
  final chunk no longer overwrites an earlier ERROR (port of upstream fix
  #2178)
- **External tool results no longer emit a duplicate `ToolResultStart`**: a
  SUBMITTED external call already emits its start event at submission, so a
  wait that ends without a matching result (canceled, timed out, or unmatched
  submission) now emits only the delta/end (upstream #2167 class)

## [v2.0.7] - 2026-08-11

### Added
- **K8s workspace hardening** (`workspace/k8s.go`): `PodSecurityContext`
  (RunAsNonRoot, RunAsUser, RunAsGroup, FSGroup), `ResourceRequirements`
  (CPU/Memory limits and requests), `ServiceAccountName`, Labels + Annotations
  on created Pods, `PodTTLSeconds` (default 3600, anti-leak cleanup via
  `activeDeadlineSeconds`), `ImagePullPolicy` (default `IfNotPresent`),
  `DisableServiceAccount` (`automountServiceAccountToken: false`), and
  `SecretToken` (`model.SecretStr`) alongside the plain `Token` field
- **Read-only Kubernetes cluster tools** (`workspace/k8s_tools.go`):
  `NewKubectlGetTool` (15 resource types; `secrets` BLOCKED) and
  `NewKubectlLogTool` (tail/since/container) — 30s timeout, no cluster mutation
- `examples/k8s_workspace` demonstrating the usage pattern

### Changed
- Extracted `buildPodManifest()` for testability

### Fixed
- Duplicate timeout in `runKubectl` (now respects the parent context deadline)
- Replaced GNU `find -printf` with a POSIX-compatible alternative

## [v2.0.6] - 2026-08-10

### Added
- **Web UI Studio** (`webui/`): embedded single-page web interface for agent
  interaction; zero-dependency SPA served via `go:embed` with streaming chat,
  thinking-block display, tool-call visualization, human-in-the-loop
  confirmation, session management, and model browser; mount with
  `service.HandlerWithWebUI` or use `webui.Handler` directly
- **Reranker interface + RerankedIndex** (`rag/`): `Reranker` interface and
  `RerankedIndex` wrapper that re-scores retrieval results for improved
  precision
- **Eval harness** (`replay/`): `Scorer` interface, `EvalTape`, and
  `AssertTape` for replay-based agent evaluation with pluggable scoring
  functions
- **CostTrackerMiddleware**: hard USD spend cap via `WithMaxCostUSD`; currency-conversion
  display support (`WithExchangeRate`, e.g. CNY)
- **GuardrailMiddleware** (`middleware/`): output content safety filtering
  with three actions — `Block` (rejects with `ErrGuardrailBlocked`), `Redact`
  (replaces with placeholder), `Warn` (allows with metadata flags); built-in
  rules: `KeywordBlockRule`, `KeywordRedactRule`, `MaxLengthRule`,
  `CustomRule`
- **RedisFullStorage** (`storage/`): 28-method `FullStorage` implementation
  backed by Redis with TTL, prefix isolation, and atomic operations
- **SecretStr**: `UnmarshalJSON` support + dual-field (`APIKey`/`SecretAPIKey`)
  across all 22 API-key configs (model, TTS, embedding, workspace, hub, and storage adapters) for safe key handling
- **`errors.AgentError.Is()` method**: sentinel matching via `errors.Is`;
  `AgentMessage()` for LLM-facing error descriptions
- Spanish README (`README.es-ES.md`) — first community PR from a human
  contributor (@webbrain-one, #3)
- Werewolves multi-agent game demo (`examples/werewolves`) plus 3 more
  examples; 35 new tests from the adversarial-review pass

### Added — Edge & Embedded Intelligence
- **ConnectivityAwareModel** (`model/connectivity.go`): wraps local + cloud
  ChatModel with internal circuit breaker; routes to cloud when online, falls
  back to local (Ollama) when offline, auto-recovers via single-probe half-open
- **PubSub interface** (`messagebus/pubsub.go`): minimal pub/sub contract for
  IoT protocols with QoS (0/1/2), retain, configurable buffer size
- **MQTT adapter** (`messagebus/mqtt/`): Eclipse Paho-based PubSub
  implementation with auto-reconnect, topic prefix, credentials; build tag
  `mqtt` to avoid bloating non-MQTT builds
- **Device framework** (`device/`): `Connector` interface + 4 pure-Go hardware
  drivers (Serial via termios, GPIO via chardev, CAN via SocketCAN, I2C via
  i2c-dev) — all `//go:build linux`, zero CGO
- **DeviceTool**: wraps any Connector as `tool.Tool`; sensors auto-allowed,
  actuators require bypass-immune ASK; integrated watchdog kick on success
- **SensorTool**: read-only sensor tool with JSON output and auto-allow
  permissions
- **SensorMiddleware**: injects live sensor readings into system prompt
  (`[SENSOR DATA]...[/SENSOR DATA]`) with configurable max-token budget to
  prevent context bloat
- **Watchdog**: timer-based safety; if `Kick()` not called within timeout,
  triggers safe-state callback (motor off, valve close, etc.)
- **CI cross-arch job**: build verification for linux/arm64, arm, mips64le,
  riscv64 with binary size check (< 18MB)
- 4 edge examples: `edge_offline`, `edge_sensor`, `edge_serial_robot`,
  `edge_fleet`
- 4 docs: edge-deployment.md, device-tools.md, offline-operation.md,
  multi-device.md

### Added — Security & Audit
- **Audit logging** (`audit/`): new package with structured `Logger` interface
  and 4 implementations (InMemory, File/JSON-Lines, Multi fan-out, Nop); 10
  action types; context propagation via `WithLogger`/`GetLogger`
- **Sandbox execution events**: 3 new event types — `tool_exec_start`,
  `tool_exec_end`, `tool_policy_denied` — providing visibility into the
  orchestrator execution layer
- **Sandbox Policy enforcement**: `sandbox.Policy` now actually controls tool
  execution; `OrchestratorConfig.Policy` blocks tool calls that violate
  filesystem/network/process policies before execution
- **Process-group isolation** (`proc_unix.go`/`proc_windows.go`): child
  processes killed as a group on timeout via `Setpgid` + `SIGKILL` to process
  group, preventing orphans and fork-bombs
- **Interpreter attack detection** (`CheckInterpreterAttack`): detects
  dangerous API calls hidden inside interpreter inline-code flags
  (`python -c`, `node -e`, `perl -e`, `ruby -e`, `lua -e`, `php -r`); checks
  for `os.system`, `subprocess`, `child_process`, etc.
- **Write hardening**: 10 MB size cap (`MaxWriteBytes`), atomic writes via
  `fsutil.WriteFileAtomic`, executable-extension detection triggers
  bypass-immune ASK for .sh/.py/.exe/.dll etc.
- **Expanded dangerous paths**: added 20+ credential files (.kube/config,
  .aws/credentials, .docker/config.json, SSH private keys, .gnupg/*) and 4
  directories (.kube, .aws, .docker, .gnupg) to the safety layer
- **awk removed from read-only allowlist**: `awk` can execute arbitrary
  commands via `system()` and write files

### Changed
- **`exception` package removed**: all types consolidated into `errors/`; no
  more split hierarchy

### Fixed
- Data race in `a2a/grpc` `Server.Close` vs the Listen accept loop
- Watchdog timer race in device tests
- `TextBlock` JSON serialization in the werewolves example
- `/static/` prefix path resolution for CSS/JS assets in webui

## [v2.0.5] - 2026-08-04

### Added
- **Ported 25 features from AgentScope Python**, including:
  - **5 workspace backends**: Kubernetes (`workspace/k8s.go`), OpenSandbox,
    Daytona, Apple Container, Bubblewrap
  - **Gemini TTS** (`tts/gemini.go`): text-to-speech via the Gemini
    generateContent API with audio response modality; default model
    `gemini-2.5-flash-preview-tts`
  - **Document parsers** (`rag/parser/`): Parser interface with 5
    implementations — `TextParser`, `PDFParser`, `WordParser`, `ExcelParser`,
    `PPTParser` — all producing `rag.Document` slices with configurable text
    chunking and overlap
  - **Multi-tenant RBAC** (`access/`): four permission levels
    (`none`/`read`/`write`/`admin`) across four resource kinds
    (`credential`/`agent`/`knowledge_base`/`session`); principals can be
    users, groups, or organizations; pluggable `Store` interface
  - **Component Hub** (`hub/`): `Hub` interface for browsing, searching, and
    installing MCP tools and skills from remote registries; `MCPHub`,
    `SkillHub` adapters; multi-hub `Registry` for unified search
  - **More retrieval and storage backends**: Elasticsearch, Milvus, and
    MongoDB indexes (`rag/`); SQL storage backend (`storage/sql.go`);
    cursor-based pagination for `list_messages`
  - **Model cards**: Kimi K3 (256K context, 64K output, vision + video +
    thinking), qwen3.7-plus (131K context, thinking), GLM-5.2 (131K context)
  - **`OnCheckPermission` middleware hook**: wraps the permission check before
    tool execution; enables custom authorization, audit logging, or dynamic
    permission policies (middleware hook count 6 → 7)
- **Six Go-native capabilities**:
  - **Deterministic Replay** (`replay/`): record/replay middleware capturing
    model-call request/response pairs into JSON tapes; replay without calling
    the LLM for offline CI/CD testing
  - **Hot-reload Config** (`hotreload/`): polling-based file watcher with
    generic `Reloader[T]` and atomic pointer swap; JSON/YAML/TOML parsers
  - **WASM Sandbox** (`wasm/`): execute WebAssembly modules with strict
    resource limits (memory, time, instruction count/fuel); auto-discovers
    `wasmtime`, `wasmer`, or `wasm3` CLI runtimes
  - **gRPC-style TCP A2A transport** (`a2a/grpc/`): bidirectional
    agent-to-agent communication over newline-delimited JSON on TCP; `Server`
    + `Client` with streaming support
  - **Agent Load Testing** (`bench/`): scenario-based benchmarking with
    configurable concurrency, duration, and ramp-up; throughput, latency
    percentiles (p50/p95/p99), and error breakdowns
  - **Generic Pool with backpressure**: bounded queue (`ErrPoolFull`) and
    atomic `PoolStats`, building on the fan-out `AgentPool` introduced in
    v2.0.4

## [v2.0.4] - 2026-07-13

### Added
- **v3 production infrastructure layer**: `protocol`, `loop`, `runtime`,
  `metrics`, `tracing`, `sandbox`, `platform` packages; universal agent loop
  with state machine and event streaming
- **Coding agent infrastructure**: fan-out `AgentPool`, `agenttest` mock-model
  harness, project/settings config, MCP stdio server, CostTracker + metrics
  middleware, prompt composer/providers, resilience primitives (circuit
  breaker, rate limiter, model wrapper)
- **6 new built-in tools (15 total)**: MultiEdit, ApplyPatch, WebFetch, Spawn,
  LSP, Notebook
- **Tool backend routing**: read/write/edit tools route through a configured
  workspace backend (`tool.WithBackend`), closing sandbox isolation for file
  tools
- **AgentManager** for subagent lifecycle; **SkillManager**; Windows safety
  checks; `InMemoryProvider`
- **Anthropic prompt caching** (opt-in) + prompt-cache token accounting in
  loop events and budget
- **JSON-Schema tool input validation**
- **Prometheus metrics provider** + optional `/metrics` endpoint
- **OpenAI TTS** (`tts/openai.go`): OpenAI Audio Speech API
  (`/v1/audio/speech`) with streaming support
- **Streaming error propagation**: `ChatResponse` carries `Error` and
  `StopReason`
- **Production hardening (first pass)**: WebFetch SSRF guard (blocks
  loopback/private/link-local incl. cloud metadata), MCP subprocess env
  isolation, per-tool timeout + result cap, opt-in workspace-root jail for
  file tools, token and duration budgets on the loop path, atomic file writes,
  HTTP server hardening (`ReadHeaderTimeout`/`IdleTimeout`/body caps) +
  `/healthz` + `/readyz` + graceful shutdown, credential redaction in URLs and
  logs, OTEL span attributes and per-label metrics, fuzz targets + coverage
  step in CI
- Gemini schema sanitizer (const→enum, removes `$ref`/`$schema`/
  `additionalProperties`), JSON repair utility for truncated tool-call inputs,
  Ollama formatter `tool_name` field, Gemini synthetic tool-call ID generation
- STABILITY.md documenting versioning and stability tiers

### Changed
- **BREAKING**: module path migrated to `/v2` — import
  `github.com/alanfokco/agentscope-go/v2/pkg/agentscope/...` (the repository has
  since moved to `github.com/agentscope-ai/agentscope-go`; see `[v2.0.11]` →
  "Changed — repository and module path move")
- Deprecated `ReActAgent`; examples migrated to `UnifiedAgent`

### Fixed
- OpenAI-compatible API: use `max_completion_tokens` instead of the deprecated
  `max_tokens` wire field
- Anthropic formatter: drop empty text/thinking blocks (fixes 400 responses)
- Gemini formatter: drop empty text/thinking blocks (fixes 400 responses)
- Event-forwarder goroutine leaks and torn reads in managers/schedulers
- Kept HITL/external tools off the concurrent batch path
- 10 code-review fixes (middleware bypass, HITL backfill, safety regex, races,
  panics)
- Credential leakage via URLs and logs

### Security
- Closed the bash read-only classification bypass (write redirects are no
  longer auto-allowed) plus 8 further hardening fixes
- Removed `curl`/`wget` from the read-only bash allowlist

## [v2.0.3] - 2026-06-25

### Added
- 9 model provider adapters (OpenAI, Anthropic, DashScope, DeepSeek, Gemini,
  Ollama, Moonshot, xAI, OpenAI Responses API)
- 54 bundled model cards with context sizes, capabilities, and status
- UnifiedAgent (v2) with native API-level tool calling and streaming
- ReActAgent (v1) with text-based tool calling protocol
- 9 built-in tools: Bash, Read, Write, Edit, Glob, Grep, ResetTools,
  TaskCreate/Get/List/Update, Schedule (Create/Delete/List/View)
- Bash safety analysis with AST-level injection detection
- 6-hook middleware system (OnReply, OnReasoning, OnModelCall, OnActing,
  OnSystemPrompt, OnCompressContext)
- Per-tool middleware support
- Built-in middleware: TracingMiddleware, TTSMiddleware,
  ReplyBudgetControlMiddleware, LongTermMemoryMiddleware
- Permission engine with 5 modes (Default, AcceptEdits, Explore, Bypass,
  DontAsk)
- MCP client (Stdio + HTTP JSON-RPC) with MCPTool adapter. There has never been
  an SSE/streamable-HTTP transport; an earlier revision of this line claimed one
- A2A (Agent-to-Agent) HTTP protocol
- Agent Teams with Leader/Worker coordination tools
- Pipeline with Then/If combinators + MsgHub for multi-agent routing
- Embedding models (OpenAI, DashScope, Gemini, Ollama) with batch processing
  and caching
- RAG with InMemoryIndex and Qdrant vector store
- TTS (DashScope standard + CosyVoice realtime)
- Audio caption streaming (PCM to WAV) for OpenAI/DashScope omni models
- Context compression with structured summaries and tool result truncation
- Workspace sandboxing (Local, Docker, E2B)
- HTTP Agent Service with REST + SSE streaming + AG-UI protocol
- InMemory + File + Redis storage backends
- InMemory + Redis message bus with registry operations
- Scheduled task execution (one-shot and recurring)
- Configurable ID factory (GenerateID/SetIDFactory)
- ClientOptions for all model providers (Timeout, DefaultHeaders, Transport)
- mem0 REST API memory store adapter
- SubagentHitlProjector with durable storage and 5 event types
- 25 examples covering all major features
