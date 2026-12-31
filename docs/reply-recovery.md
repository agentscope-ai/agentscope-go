# Reply recovery

Reply recovery is an opt-in UnifiedAgent feature that persists a typed,
versioned recovery snapshot through the configured `StateSaver`, so an
interrupted reply can be resumed without losing its built-in reply-budget
counters or its remaining iteration budget. It complements the existing
checkpoint mechanism: checkpoints already carry conversation state, while
recovery adds the per-reply execution state needed to continue the same
logical reply after a crash.

## Enable and resume

Add `agent.WithReplyRecovery()` and a `StateSaver` to opt into durable built-in
reply-budget state. Restore through `LoadCheckpoint` and `WithState`, then call
`ResumeReplyStream(ctx)` to continue the same reply without appending user input.
Calling `Reply`, `ReplyStream` or `ReplyStreamMessage` starts a fresh logical reply with fresh counters,
and its new input closes the calls the checkpoint left without a result instead
of continuing them (see
[validation, permissions and recovery](tools.md#validation-permissions-and-recovery)).
Missing, completed, corrupt or unsupported recovery snapshots fail before work.

Recovery persists an owned, versioned `ReplyRecoveryState`: reply ID, active
status, next iteration and built-in token/USD budget counters. Safe points cover
initialization, successful model responses, tool batches, parked interactions and
accepted terminal events. A terminal swallowed by middleware does not complete
the checkpoint. Save failures stop recovery execution and surface as errors,
including when middleware swallows a core terminal. `SaveCheckpoint(ctx) error`
exposes persistence failures directly; legacy `Checkpoint` still logs them.

## Schema versions

Legacy checkpoints keep schema 1. Checkpoints carrying recovery state use schema
2; older readers reject them. Checkpoints of an agent holding thread
state (`AgentState.PeerSummary` or `ThreadCursor`) use schema 3, with or without
recovery state; readers from before schema 3 reject them.
`agent.StateSchemaVersion` is the newest schema `LoadCheckpoint` accepts, not the
version every write carries. New readers accept older conversation state, but
explicit resume needs the typed recovery snapshot. Roll back to an older binary
using a pre-recovery checkpoint or start a fresh conversation; do not strip
budget fields to simulate a successful resume. Budget snapshots reject unknown
versions, negative/nonfinite counters and oversized namespaces on save/resume.

## Limits of the contract

Recovery budgets account for successful logical responses observed by the
built-in middleware. They are not a hard cap on physical retries, auxiliary
requests or in-flight spending. Custom middleware state is outside this typed
protocol. A crash between provider execution and a successful checkpoint can
lose unpersisted observations. Tool batches can be re-executed after a crash;
tools still need idempotency appropriate to their side effects. Restored pending
tools are checked against the current toolkit, permissions and input validators.
Unfinished allowed/asking calls return to pending on explicit resume, so a saved
approval cannot bypass current policy; recorded results are retained.
Concurrent recoverable replies on one agent are rejected until actual core
completion, even if cancellation already closed the outward event channel.
Recovery middleware may invoke its reply handler at most once; invocations after
the middleware output is sealed are rejected without executing another core.
This API applies to UnifiedAgent replies; the loop bridge does not provide
reply recovery.

## Durable local approvals

To release the worker while a human considers a local tool call, use a
private directory and a stable session ID. On restart, supply the same
agent name and session ID, the current toolkit and current host permissions.

```go
saver, err := storage.NewInterruptFileSaver(dir)
if err != nil {
    return err
}
a := agent.NewUnifiedAgent("bot", prompt, model,
    agent.WithState(&agent.AgentState{SessionID: sessionID}),
    agent.WithStateSaver(saver), agent.WithReplyRecovery(),
    agent.WithDurableApprovals(), agent.WithToolkit(tools),
    agent.WithPermissionContext(policy))
```

1. Call `ReplyStream` and drain it. A `RequireUserConfirmEvent` carries
   `Metadata["interrupt_id"]` as a string. The prompt is already saved.
   The stream ends with `ReplyInterrupted`. No lock is held while waiting.
2. To redisplay an open request, call `ResumeReplyStream(ctx)`. Only the
   session ID is needed in `WithState`. The agent loads the checkpoint
   through the extension. Ordinary checkpoint APIs are disabled.
3. Authorize session access before displaying or answering. Call
   `a.ResumeInterrupt(ctx, sessionID, agent.InterruptID(id), agent.ApproveOnce)`
   or use `agent.RefuseOnce`. Drain the returned stream. A later prompt
   gets a new ID. A stale answer or busy session returns
   `agent.ErrInterruptConflict`. Reload after a conflict or I/O error.

For a managed host (#337), map the session-unique call ID in `Asks` and
`Confirm` to the durable interrupt ID. Preserve that mapping across restarts.
Ignore answers to closed prompts, even if a provider reuses its tool call ID.
Never assign a closed host ID to a new prompt.

Optional `WithApprovalTimeout(d)` sets an absolute deadline for each new
prompt. At or after the deadline, expiry counts as refusal even if the
process was offline. New input
closes the previous wait. Queued confirmations cannot answer it.

The saver locks the session across synchronous execution and the atomic
result write. A long tool holds this lock even if it ignores cancellation.
Reentry fails immediately. On recovery a stored approval is checked again
under current policy. If execution started and no result survived, recovery
records an interrupted result with unknown outcome. Verify external effects
before requesting the operation again. This provides no exactly-once guarantee.

Use a local filesystem with OS locking and atomic replacement. Never remove
lock files, restore old files over live records, or discard deletion markers.
To stop or evict a session, call `LockedSession.Delete` with the loaded
version. Every successful
write survives a subsequent callback error. Recreating a session changes its
lifetime. This dedicated saver is independent of checkpoint history.
`ListSessions`, `LoadState`, `SaveState` and `DeleteSession` return errors.
Importing, forking and rewinding sessions are unsupported. Use streaming
replies with one local non-streaming tool per model step. This mode excludes
`Observe`, `NewConversation`, external tools, concurrent batches and the loop
bridge.

## Optional completed-reply history

Use `storage.NewInMemoryCheckpointHistoryStorage(limit)` in place of a plain
`StateSaver` to retain up to `limit` completed replies per session. History is
off by default. This reference backend is process-local; the limit counts
revisions rather than bytes. Ordinary crash-recovery checkpoints still replace
the normal latest state and do not become history revisions.

After a reply completes, use `ListCheckpointRevisions(ctx, sessionID)` to get
the retained revisions oldest first. Older revisions are pruned on write;
deleting a session removes both its latest state and its history. Revisions
are not sessions and do not appear in `ListSessions`.

Call `agent.ForkCheckpointRevision(ctx, saver, sessionID, revision, newID)` to
save a new session without changing the original. The destination ID must not
exist. Read the branch with `agent.LoadHistoryForkCheckpoint(ctx, saver, newID)`.
Pass its state via `agent.WithState`, the history saver via
`agent.WithStateSaver`, and the destination's current trusted policy via
`agent.WithPermissionContext` before starting a new reply. Unlike the live
`ForkSession`, a revision fork does not store working-directory grants, permission rules,
tool activation, caches, middleware state, or the historical reply's ID or
recovery data. Later saves on the branch still omit grants. If a host separately
enables ordinary reply recovery, a new reply on the branch can produce its own
recoverable checkpoint; it cannot recover any historical reply. Fork-marked
states use the history-only schema 4. Both older guarded loaders and the
ordinary `LoadCheckpoint` reject it; `StateSchemaVersion` remains 3.
The opt-in reader requires the fork marker and does not accept ordinary
checkpoints.

The fork carries past text and the conversation summary. Tool history is
display-only in `AgentState.HistoryFork`, kept separate from model messages
and executable tool calls. Old unfinished calls have Pending display status,
not an approval or retry handle; a valid new input changes that display status
to Closed. Attachments and provider-specific content are not restored in this
version. The destination can make new tool calls only through its normal
current policy. There is no in-place rewind, old-call retry, or interrupt
resume in checkpoint history. Backends should protect the stored conversation
data even though it carries no authority.
