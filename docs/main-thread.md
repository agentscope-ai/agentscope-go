# Main Thread: one session shared by a cloud and an edge agent

The `thread` packages let a cloud agent and an edge (on-device)
agent serve one continuous user session. Each keeps its own context, model and
tools. They share an append-only log, the Main Thread, that holds only what
was published: the user's input, the text the user actually saw, which tools
ran (each call's name and arguments, cut at 200 characters, never outputs),
summaries one side wrote for the other's window, ownership changes, background
tasks and their progress, reports, artifacts and markers. A Coordinator is the
single writer of that log. The design was proposed in
[#117](https://github.com/agentscope-ai/agentscope-go/issues/117).

[`thread`](../pkg/agentscope/thread/) holds the log entries and stores, the
projection of entries into a participant's context, the Coordinator, the
usage ledger, the tool-output list, leases and the contracts a participant,
a router and a forker implement (`runtime.go`).
[`thread/participant`](../pkg/agentscope/thread/participant/) adapts one
`UnifiedAgent` (`AgentParticipant`) or a cloud master with sub-agents
(`TeamParticipant`) and provides the thread tools an agent uses to transfer,
assign, report and read.
[`thread/route`](../pkg/agentscope/thread/route/) provides a router with three
modes, host rules and an optional classifier
([Routing modes and the classifier layer](#routing-modes-and-the-classifier-layer)).

`thread`, `thread/participant` and `thread/route` are **Stable** (see
[STABILITY.md](../STABILITY.md)). The schemas, the prompts and the default
installation of the `transfer`, `assign_task` and `report` tools are still
**Experimental**; their Go API is Stable. The repository tests are offline, with
scripted participants and scripted models. Live evaluations on long multi-turn
coding sessions are recorded in
[Main Thread design](design/main-thread.md#17-evidence). With only the host
switching sides, and the transfer, assign and report tools left out, Main
Thread scored higher than a summary handoff at each switch in all four runs.
The latest used 12 new tasks: +29.1 points [+13.1, +44.2], at 0.92 times the
handoff's cloud cost [0.76, 1.09]. In one earlier run, on DeepSeek, it cost
1.67 times as much [1.29, 2.06]; that was before #313 and was not run again.
With the tools on, which is the default, two
older runs showed no lead over the handoff. After up to three rounds of compiler
errors their scores were close to its; before them, one run was clearly behind.
There, only Main Thread could move turns between the sides.

[Main Thread design](design/main-thread.md) explains why the runtime is
shaped this way, what it replaces, how it behaves across failures, what the
prototype and library evaluations measured and what is left open.

## Run the offline example

```bash
go run ./examples/main_thread
go test -count=1 ./pkg/agentscope/thread/... ./examples/main_thread
```

The [example](../examples/main_thread/) runs a short session between an edge
agent and a cloud team (a master with one researcher): a query the cloud
answers with its researcher, a transfer of the foreground to the edge, a
query the user names for the edge, and a query that needs the device's tools,
for which the edge assigns a background task to the cloud whose report wakes
it. It prints the log, the owner and the ledger. Every model is scripted, the
routing classifier is the offline fake, and nothing leaves the process.

## Concepts

**Participants.** A participant implements `thread.Participant`. Its
`thread.Descriptor` gives its name, zone (`edge` or `cloud`), context window,
the budget of a summary written for it, the longest brief it accepts, its
tool groups and a description. `participant.SystemPromptSection` renders the
peers' descriptors for an agent's system prompt, with a line inviting a
handover through `transfer`. For a participant whose `PrepareOptions.Tools`
leave `transfer` out, render it with the same options' `SystemPromptSection`
method, which drops that line. That line is Experimental, like
the schemas of `transfer`, `assign_task` and `report` and their place in the
default tools: a host that must not depend on the default names its tools in
`PrepareOptions.Tools`. A descriptor with `BackgroundOnly` set belongs to a
participant that only runs tasks; see
[A participant for background tasks only](#a-participant-for-background-tasks-only).

**One owner at a time.** Exactly one participant owns the foreground. Only the
owner's foreground activation reaches the user. Every owner change increments
the epoch; reply and owner-change writes carry a guard `{owner, epoch}` that
the store checks, so output from a participant that lost the foreground can
never be written as a reply. It is kept as a report with a
`rejected_output` marker instead.

**No privacy classes.** Every participant may read every entry, and the
cloud imports the edge's entries like any others. Keeping some data on the
device is future work; see [Main Thread privacy](design/main-thread-privacy.md).

**Cursors.** Each participant reports the last entry it imported
(`ParticipantState.Cursor`). The cursor and the imported content change in
one state update; a `UnifiedAgent` keeps them in `AgentState.ThreadCursor`
(`agent.ApplyThreadUpdate`, `agent.WithThreadInput`).

The invariants the Coordinator keeps are listed in
[`thread/doc.go`](../pkg/agentscope/thread/doc.go).

## How a query flows

1. `Coordinator.Submit` appends the user input.
2. If an activation is running, the input is steering for the current owner and
   arrives at its next safe boundary (after a tool step, before the next model
   call). Routing only happens at a query boundary.
3. Otherwise `Config.Router` picks the owner (`thread/route` provides one; see
   [Routing modes and the classifier layer](#routing-modes-and-the-classifier-layer)).
   A change appends an owner change based on the input. Without a router the
   query stays with the owner when it may take it, else goes to the first
   available participant that may (a participant the query names comes
   first). A `BackgroundOnly` participant never may.
4. The Coordinator imports what the owner has not seen (see "Context and
   summaries"), then starts its activation. Its events stream to the user.
5. When the activation ends, the visible text and the tool digest are sealed
   into a reply entry. An interrupted run gets an `interrupted` marker. A
   failed one gets a `failed` marker with the error, `unknown_effects` when
   it had called tools, then one failover to the first other available
   participant, or `no_owner`. The entry that ends the run (the `failed`
   or `interrupted` marker, else the reply) lists the inputs it took besides
   its trigger (`Entry.Steered`): the steering and the older inputs its cycle
   carried as context. An input that found no owner waits parked: it does
   not count toward `Limits.MaxPendingInputs`, at most that many are kept
   (the oldest beyond that is retired and stays in the log as context), and
   a later cycle imports it as context.

### Failover

A user message never changes the route while an activation runs: it steers
the running owner. The failover is the one automatic handover. When the
owner fails, the Coordinator picks the first other available participant
(once per query) and queues its activation; if that participant is running a
background task, the failover waits behind the task instead of interrupting
it. The new owner's input is one line:

```
[cloud failed: <reason> (#41). You now answer the user: continue their request #37 "<the request, at most 120 characters>" from where cloud left off. What cloud did is in the summary and the entries above; its latest progress is #40.]
```

The import that goes with it brings the `failed` marker and the failed
run's last progress, so the new owner reads the error and the task state
instead of being told them at length. The new owner also takes the inputs
that steered the failed run. Without a new owner the request ends with
`no_owner`, and its steering with it. A failed wake does not fail over (its
report was already answered); the inputs that steered it are queued again.

A response that stops at its output limit can cause a failover too. With model
streaming, which is the default, it ends the reply with an error, so the
request moves to the other side. The opt-in
[`WithLengthContinuation`](streaming.md#one-time-text-continuation) can
complete a text-only answer of an OpenAI Chat Completions model, but not a cut
tool call. Without streaming, a response that holds only a cut tool call ends
the reply with an error as well. The live evaluations ran without streaming and
let such a call fail without ending the reply, so they do not cover this.

## Routing modes and the classifier layer

`route.New(route.Config{Mode: ...})` returns a `*route.Router`, which
implements `thread.Router`:

| Mode | Home | The classifier decides |
|---|---|---|
| `local_based` | edge | go to the cloud only for stronger reasoning or cloud-only tools |
| `cloud_based` | cloud | go to the edge only for simple requests or device-only tools and data |
| `hybrid` | none | the edge whenever it can answer correctly (cheaper, keeps data on the device), else the cloud; a query it leaves open goes to the cloud |

The decision order is fixed: availability, a participant the user named, a
tool group the query needs that only one side holds, host rules, the
classifier, then the mode's default. A classifier problem does not stop
routing: the query falls through to the default in these cases:

- there is no classifier;
- the state cannot be built;
- `route.Config.Authorize` denies the dispatch;
- the call, including its dispatch authorization, fails or runs out of
  `route.Config.Timeout` (default 10 s; a negative value removes the bound,
  and the bound holds for a classifier and an authorizer that honor their
  context);
- the answer is invalid;
- its confidence is below the threshold;
- it chose a participant more than `route.Config.MaxLag` entries behind.

In `hybrid` the default is the cloud, whoever owns the session, and the edge
only when the cloud is not a candidate. With the configured edge and cloud
as the only participants, a query the earlier steps leave open goes to the
edge only when the classifier picks the edge at or above the threshold and
within `MaxLag`. `MaxLag` limits the classifier's choice only. The default
participant gets the query even when it is behind, and imports what it
lacks.

The cloud counts as offline when `thread.Config.Available` reports it. With two
participants, the edge is then the only candidate. If the cloud is unreachable
but reported available, an open query still goes to it, and the edge gets
the query only after that cloud run fails and failover moves it. A hosted
classifier on the same failing network can add its timeout first.

The classifier is any `classifier.DispatchClassifier`: Jev (hosted, or a
local Piccolo server through the Jev adapter), Bailian, OpenAI Decisions or
the offline fake. The router asks it one Choice question
(`route.QuestionID`) over a state bounded by `route.Config.Budget`. The
budget counts tokens with `route.Config.Count`, which by default estimates
four characters per token. With English prose the default budget keeps the
state within Piccolo's 8,192-token prompt, even with `IncludeHistory`; code
comes close, and text that tokenizes more densely, such as Chinese, can
exceed it. For such text, set `Count` to the classifier's tokenizer or lower
the budget: a prompt the classifier rejects is a failed call, and the query
falls through to the default. By default the state is what a classifier
routing from the query alone sees:

- the query, cut to 1,500 counted tokens;
- the participants' names, zones, windows, availability and tool groups.

`route.Config.IncludeHistory` adds the session's history:

- the summary the cloud wrote for the edge window;
- recent published entries as text, with the names of the tools each reply
  used (arguments and outputs never appear);
- each participant's lag and whether it owns the session.

The local_based and cloud_based questions say what the state holds, so they
name the summary and recent entries only with `IncludeHistory`. The hybrid
question states what each side costs and holds, adds no rule of its own and
does not describe the state. Each participant's choice says what its model
holds in context (the cloud the whole session, with the full results of its
own tool calls; the edge its window, the last published messages, any
summary and its own notes), followed by the host's description.

The question carries no warning about the state's content: a state that
steers the classifier can cost quality or money. The state holds the query,
and with `IncludeHistory` the summary and recent entries, whatever the
classifier's endpoint, so a hosted classifier sees them. `route.BuildState`
returns the exact state for logs. The Coordinator records each classifier
call in the ledger under the participant name `router`, kind `classifier`.

The three windows involved are therefore bounded separately: the cloud's own
window (own notes, by default from half its compaction line and at least 10,000
tokens), the edge's 8K window (peer summary and budgeted imports) and the
classifier's prompt (fixed state budget).

## Handing the foreground over

A participant hands the foreground over with `Host.Transfer` and a
structured brief: goal, done, remaining, constraints and references. The
Coordinator appends the caller's visible text and the owner change in one
guarded write and starts the target with the brief; the caller then ends
its reply after the tool step (a `UnifiedAgent` does so with
`agent.MarkHandedOff`, ending it with `types.ReplyHandedOff`). The
Transfer call never waits for a summary fork; an edge target's import waits
for the summary the transfer calls for (see the clear rule).
Unlike a sub-agent call, nothing returns to the caller: the other side
continues with the user.

In `thread/participant` the `transfer` tool makes this call. The agent calls
it alone (`agent.WithExclusiveTools`), and the reply ends with
`types.ReplyHandedOff` without another model call; `OnReply` middleware
cannot swallow that end.

## Background work

`Host.Assign` starts a task on another participant in the background; its
events are not shown to the user, except confirmation requests. Its final
answer becomes a `report` addressed to the assigner. A report with `notify`
reaches a running recipient at its next boundary, or wakes the idle owner
(at most `Limits.MaxWakesPerQuery` wakes per query; task depth is limited by
`Limits.MaxAssignDepth`). Nothing addressed to a participant is left unread:
after every activation the Coordinator checks for entries past the
participant's cursor. `thread.Leases` lets tools that touch shared resources
(for example a file path) take a lease, so two participants cannot use one
at the same time; with `Config.Leases` set, the Coordinator releases a
participant's leases after each of its activations.

In `thread/participant`, `assign_task` calls `Host.Assign`, `report` and
`publish_artifact` publish results, and `participant.Leased` wraps a tool so
each call takes the lease of the resource it names.

**Following tasks from the host.** While the Coordinator runs, each `assign`
and `report` entry reaches `Events()` (with `Foreground: false`). `Close`
stops delivering events at an arbitrary point, so entries not yet delivered
when it runs, such as the report of a task it interrupted, may reach only
the Store. A task still queued when `Close` runs gets no report then; the
next start's recovery reports it. So a host that follows tasks reads the
log (`Store.Read`) when it starts and then follows the event stream,
skipping events whose `Entry.Seq` the read already covered. The report
that ends a task sets `Task.End` to how the task ended: the reason the
assignee's run finished with (`types.ReplyFinishedReason`; a run that could
not start, for example on an unavailable assignee, ends with `error` or
`interrupted`), or `thread.TaskUnfinished` on the report recovery writes for
a task that had not ended when the session stopped. Progress reports about a
task leave `End` empty; treat any other value, including one this version
does not define, as the end of the task. When the run failed or was
interrupted after making tool calls, an `unknown_effects` marker follows the
report. An unfinished task's effects are unknown too, without a marker.
These are records of what happened, not a task state machine: a host that
needs a ledger, for example one that settles budgets or refuses to repeat an
action whose effect is unknown, builds it from these entries.

**Relation to `taskenvelope`.** [`taskenvelope`](../pkg/agentscope/taskenvelope/)
is a durable ledger for delegating a subtask to an external executor that
stays the action authority. A task here hands part of the conversation's
work to the other agent of the same session, and the log is its record.
Both write the record before the work, never redispatch, and treat a result
as information that authorizes nothing. They differ where an agent run is
not an executor call: the run streams events and asks the user to confirm,
it cannot attest its effects, and the assigner (with the user) decides what
an uncertain end means instead of waiting for validated evidence. The two
compose: a device agent's tools can dispatch each physical action through
`taskenvelope`, and a host can map task ends onto envelope states for
accounting after the fact. See the
[design note in #117](https://github.com/agentscope-ai/agentscope-go/issues/117#issuecomment-6769407061).

**Known extension point: admission.** The Coordinator commits an `assign`
entry before any host code sees it, so a ledger built from entries accounts
after the fact and cannot refuse a task. A `deny` or `ask` permission rule
on `assign_task` gates each assignment before it is committed. A host that must check a budget before a task starts
needs a hook on `Assign`, which does not exist yet; it will be added when a
host needs it. There is also no per-task budget and no per-task cancel:
interrupting the foreground or a transfer does not stop a task, and
`Coordinator.Close` does.

**Shared workspace.** When the participants' agents work on one workspace,
give each its own `tool.ReadCache` with `SetRejectStaleWrites(true)` through
`agent.WithReadCache`. A whole-file `Write` from a copy the agent read before
the other side changed the file is then refused, and the agent reads it
again; see [stale writes](tools.md#stale-writes-on-a-shared-workspace-experimental).
This includes a team's master and members: a `TeamPipeline` member runs on
the pipeline's context, not inside its master's tools, so a member without a
cache of its own has neither the read-first guard nor this check.

**Progress.** A participant reports its plan as `progress` entries of its
run. An agent with `agent.WithPlanTool` reports it with `update_plan`; each
update becomes a `progress` entry, and the call stays out of the reply's tool
digest. The plan is injected ahead of the history on every call, so each
update makes the history miss the prompt cache on the next one.
`agent.WithPlanAfterLatestInput` puts it right after the newest user message
instead, so a plan update re-sends only the current turn uncached. Imported
entries, notes and boundary input are user messages too, and each one moves
the plan, so the steps since the previous input miss the cache once; a
participant that imports often and rarely updates its plan may cache better
with the default. Its effect on answer quality has not been measured.
A projection shows only the newest progress of a run that is still going;
once the run replied, transferred, reported, answered late or was
interrupted, its progress drops out. A failed run keeps its last progress
visible, which is what a failover or a recovery points at.

### A participant for background tasks only

A participant runs one activation at a time, so a task on the cloud
participant makes the next query to the cloud wait. A second cloud
participant takes the tasks instead. Set `BackgroundOnly` in its descriptor
to keep it out of the foreground:

```go
workerDesc := thread.Descriptor{Name: "worker", Zone: thread.ZoneCloud, Window: 200000,
    BackgroundOnly: true, Description: "Writes long reports; has the web and file tools."}
```

It runs what `Host.Assign` gives it, like any other participant. The
Coordinator, not the router or a prompt, keeps the foreground from it:

* The router does not see it. If a router names it anyway, the default rule
  decides, and that rule skips it. A query that names it (`Query.Explicit`)
  ends with a `no_owner` marker that quotes `thread.ErrNotAllowed`; the
  router is not asked. As always, an input sent while a reply runs steers
  that reply if the reply still takes it, whatever the input names.
* A failover skips it. When nobody else is available, the request ends with
  `no_owner`.
* A `Transfer` to it returns an error before anything is written. The caller
  keeps the foreground, and with the `transfer` tool its model sees the error.
* A log written before the field was set may name it as the owner. It then
  resumes no request, and no report wakes it. The open requests are routed
  again, and the input of the participant that takes them names each one and
  warns that earlier work on them may or may not have taken effect. A request
  that waits for the next message after two restarts keeps its warning until a
  participant takes it.
* `NewCoordinator` refuses a configuration in which every participant has the
  field set.

Its peers read in their prompt that it only runs background tasks. They do not
see tool groups, so the description should say what it can do. The field does
not stop summaries: a cloud participant that implements `thread.Forker` may
write a peer summary after a task, and an edge handover may wait for it. To
prevent that, wrap the participant in a type that exposes only
`thread.Participant` and `thread.Releaser`. The participant then also gets no
notes of its own (see [Context and summaries](#context-and-summaries)), and its
agent writes the summary itself when its context fills up.

## A cloud master with sub-agents

`participant.TeamParticipant` runs the cloud side as a master with members
through `pipeline.TeamPipeline`. Each activation starts a team run whose
leader factory rebuilds the master from its persisted state (the factory
installs the TeamAssign tool, the thread tools and the participant's agent
options). `TeamConfig.Load` reads the master's persisted state, so a
participant rebuilt after a restart reports the right cursor before its
first activation; without it the participant supports only a new session.
Members never see the thread, and the member factories must not give them
thread tools. Their text never becomes a reply entry, but their tool calls
appear in the digest as `member/tool` and their usage is in the ledger.

## Context and summaries

Before each activation the Coordinator decides what the participant imports.

The cloud participants in `thread/participant` implement `thread.Forker`. A
fork is the cloud's last request plus one appended instruction, with the
same system prompt, tools and options and an output cap, so a provider with
prefix caching can reuse the cached prefix (a live run on the OpenAI
Responses API measured 97.1% cached input on peer forks; see
[Evidence](design/main-thread.md#17-evidence)). The fork sends tool choice
none by default; some providers (Anthropic, and Chat Completions endpoints
whose template strips tools when `tool_choice` is `"none"`) invalidate cached
blocks when the tool choice changes, so the `KeepForkToolChoice` option keeps
the main request's tool choice and asks the model to rewrite if it calls a
tool.
A fork never touches the agent's main context (`agent.WithForkCapture`,
`ForkSnapshot`, `ForkSummary`). A fork does not pass through the reply loop,
so the `ForkGuard` option runs the host's guardrail rules on every summary
it writes.

* **Peer summary (for the edge).** Summaries are written by the cloud's
  `thread.Forker` from a fork of its last request, without touching its main
  context. At the end of a cloud reply, when what a handover would bring the
  edge (its newest peer summary plus the entries after it, plus what the reply
  added) reaches `SummaryPolicy.PeerRatio` of the edge's window (default 0.8),
  so that a takeover, failover included, usually fits the edge's window
  without a new fork (the rule predicts the next reply's growth from the last
  one: an estimate, not a bound); also when the cloud hands the foreground to
  the edge, or when the cloud's own notes need a covering summary. The summary
  is appended as a `summary` entry with its coverage: through the cloud's last
  sealed entry, excluding entries written by others after the cloud's cursor.
  A participant runs one fork job at a time: a handover while the cloud still
  writes its own notes starts no new summary and uses the newest one plus the
  entries after it.
* **Own notes (for the cloud).** The forker also writes notes for the
  cloud's own window once its input reaches `SummaryPolicy.OwnInit` (default
  `max(10,000, CompactAt/2)` when the participant reports a compaction line,
  else 10,000; negative turns own notes off), updated whenever the input grew
  `OwnEvery` (default `max(5,000, CompactAt/16)` when `CompactAt` is known,
  else 5,000). When a job runs both a peer summary and own notes, the peer
  summary finishes and unblocks any waiting handover first, and the own notes
  follow. The Coordinator offers them to the cloud (`Forker.OfferOwnSummary`),
  which installs them at its own compaction line. Notes are offered only once a
  peer summary covers their snapshot: once they replace the history, its tool
  work could no longer reach the edge. A `UnifiedAgent` saves the offer with
  its state (`UnifiedAgent.OfferSummary`), so a team master rebuilt for the
  next activation still holds it. The next activation does not wait for the
  notes: they are written on the master that took their snapshot, even when
  a new master already runs, and offered to the new one, which matches them
  by message ID.
* **Clear rule (edge handover).** Whenever the edge is about to run after
  another participant held the foreground since the edge last acted, and a
  peer summary written for it exists, the edge's context is reset to the
  newest one: the peer summary and every entry the summary does not cover,
  the edge's own included (the reset drops them from its context). A summary
  still being written for the edge (the one a Transfer to the edge calls for,
  or one a cloud reply that just ended started) is waited for first, at most
  `ImportPolicy.SummaryWait` (default 2 minutes; a failover does not wait),
  so the handover resets to it; after the wait it resets to the newest one
  written. A summary covering entries past the handover's trigger (an input
  written before the cloud's last reply) is not used; the handover resets to
  the newest one before it. Background tasks and wakes of the edge after a
  takeover reset and wait the same way. The summary rule keeps that load
  under `SummaryPolicy.PeerRatio` of the edge's window, and within it the
  reset is one update that goes with the activation; a clear whose
  activation fails is not recorded, and the next handover clears again. An
  edge that kept the foreground (for example while the cloud ran a
  background task for it) is not cleared; it imports incrementally.
* **Incremental import.** Otherwise the participant imports the entries past
  its cursor. A cloud participant imports them in full; an edge import stays
  within a share of its window (`ImportPolicy.EdgeShare`).
* **Chunked import (edge fallback).** When an edge import does not fit (no
  peer summary exists yet, or a handover's reset outgrows the
  `PeerRatio` share because no refreshed summary arrived, for example
  because the cloud is unavailable), the Coordinator imports in chunks and
  compacts between them with `Participant.Compact` (a `UnifiedAgent` uses
  `CompactStrict`, which leaves the state unchanged on any failure). A reset
  goes first, with what fits, and is recorded once that update is applied;
  chunks that re-import entries behind the edge's cursor keep the cursor.
  After `ImportPolicy.MaxRounds` it moves on and tells the participant which
  entries to read with `thread_read`.

* **Local summary budget.** The edge's own summary comes from its agent's
  synchronous compression in the reply loop; nothing forks on the edge.
  `agent.ContextConfig.ThreadSummaryTokens` is the budget the edge's own
  summary shares with the peer summary it holds. Zero (the default) sizes it
  from the window, 3/8 of it (3,072 tokens of an 8,192-token window), applied
  while a peer summary is held. A positive value fixes it, a negative one
  turns it off, and `UnifiedAgent.SetThreadSummaryTokens` changes it at run
  time. The own summary gets what the peer summary leaves, a newly arrived
  peer summary elides an older own summary to that share at once, and the
  peer summary no longer eats the recent tail's `ReserveRatio` share. The
  peer summary's own budget, when the edge's descriptor leaves
  `SummaryBudget` at zero, is 5/6 of that total.

The tool-output list (`thread.EventList`) is opt-in: a participant that
records its tool outputs through `Host.RecordEvent` keeps them outside the
log and every context, and its peer in the other zone reads them on demand
through the host (`EventOutline`, `EventSearch`, `EventPage`; every read is
capped). Nothing is pushed, and a participant is never offered records from
its own zone. In `thread/participant`, `CaptureOutputs` on a participant
records its outputs, and the `event_read` tool, installed on the peer, reads
them.

## Wiring

```go
store := thread.NewMemoryStore() // or thread.OpenFileStore(path)

edgeDesc := thread.Descriptor{Name: "edge", Zone: thread.ZoneEdge, Window: 8192,
    SummaryBudget: 1024, ToolGroups: []string{"device"},
    Description: "Small on-device model with the device tools."}
prep, err := participant.Prepare(edgeDesc, participant.PrepareOptions{})
// handle err
edgeAgent := agent.NewUnifiedAgent("edge", edgePrompt, edgeModel,
    append(prep.Options(),
        agent.WithToolkit(tool.NewToolkit(append(prep.Tools(), deviceTools...)...)),
        agent.WithPermissionContext(permission.NewContext(permission.ModeDefault)),
        agent.WithContextConfig(&agent.ContextConfig{ContextSize: 8192}))...)
edge, err := prep.Participant(participant.AgentConfig{Descriptor: edgeDesc, Agent: edgeAgent})
// handle err

cloud, err := participant.NewTeamParticipant(participant.TeamConfig{
    Descriptor: cloudDesc, Master: buildMaster, Members: members,
    Load: loadMasterState}) // reads the checkpoint buildMaster restores from
// handle err

// Classifier: any classifier.DispatchClassifier, or nil for rules and defaults only.
router, err := route.New(route.Config{Mode: route.Hybrid, Edge: "edge", Cloud: "cloud",
    Classifier: jevClassifier})
// handle err

coord, err := thread.NewCoordinator(ctx, thread.Config{
    Store: store, Participants: []thread.Participant{edge, cloud}, Router: router})
// handle err
defer coord.Close()

go func() { for ev := range coord.Events() { render(ev) } }() // must be drained
_, err = coord.Submit(ctx, thread.Query{Text: "…"})
err = coord.WaitIdle(ctx)
```

Agents need a permission context whenever the writing thread tools are
installed. Pass host loop hooks through `PrepareOptions.LoopHooks`
(`agent.WithLoopHooks` replaces earlier hooks). A participant calls its
`Host` only after `NewCoordinator` returns: recovery changes the
Coordinator's state before it starts serving calls, so a custom participant
must not call the Host from `Bind`.

Answer confirmation requests from `Events()` with
`Coordinator.SubmitUserConfirm`. Show only events with `Foreground` set as
the reply: background tasks and late output also appear in the stream,
marked `Foreground: false`. A run that ends normally with no text and no
tool calls writes an empty reply entry; skip it when rendering. `Interrupt`
cancels the foreground activation (one still queued behind a background task
on its participant keeps the foreground until that task ends, and only then
writes its interrupted marker); a transfer, task, report or artifact its
tools had not committed yet is refused (`thread.ErrInterrupted`) and nothing
is written, and the model is told so. A write that committed just before
the interrupt reaches the participant's context as a note before its next
activation, so the agent and the log agree. Its late answer is never taken
for a later call: the agent matches external results and confirmations by
reply ID as well as tool-call ID, because some providers (Gemini) repeat
tool-call IDs across replies. `SubmitUserConfirm` refuses an answer that
belongs to no pending request of the running activation (another reply ID,
or a tool call the request does not ask about), such as a late answer to an
interrupted activation's request, and the activation's own request stays
pending for its answer. If an interrupt reaches the new owner of a Transfer while the
old owner's pre-transfer events still wait to be shown, the rest of them are
dropped from the event stream (the Transfer's reply entry still carries the
whole text), so nothing of an old owner follows a later owner's events.
While those events wait, the new owner does not start and new entry events
wait behind the Transfer's; they flow when the user reads, when the old
owner's stream ends or on `Interrupt`.

A participant must fail `Activate` when it cannot apply the activation's
Sync (or does not know whether it did); returning a channel means the Sync
was applied, and the Coordinator then records a clear's reset. The notes the
Coordinator writes into a participant's context name a `thread_read` tool
for entries an import cut or left out, so give the agent a tool by that name
that reads through `Host.Read`; `thread/participant` installs one.

## Accounting

`Coordinator.Ledger()` records the model calls participants report through
`Host.RecordUsage` and the Coordinator's own fork and classifier calls, by
participant, path (member) and kind: `main`, `fork_peer`, `fork_own`,
`classifier`, `compaction`. Unknown
usage stays unknown: a call whose usage the provider did not report is counted
as unknown, and totals give no cost when any call is unknown or unpriceable.

## Durability and recovery

`thread.FileStore` writes one JSON line per append batch and fsyncs it (and
the directory when it creates the file); a torn final line is dropped on open,
anything else malformed is an error. After an fsync failure the batch may or
may not be durable, so the store refuses further writes. Duplicate
writes with the same dedup key are idempotent. On restart the owner and epoch
come from the log, and participants' cursors from their own state.

Cycles run one at a time, so the stopped process was answering one turn:
one cycle and the inputs that steered it or waited for it. A routing owner
change is based on its input, but the router writes one only when the owner
changes, and a run writes nothing before it ends unless it reports
progress. So the turn holds every open input that no entry is based on,
wherever it stands in the log (an input sent while the previous reply was
still streaming, or right after an interrupt, ran after that reply or
marker), and the open requests with an entry after the newest finished
request (such as an input skipped by an earlier cycle that got its own
cycle afterwards). The owner resumes the turn's requests as one: the
newest of them that an entry is based on (an owner change, progress, a
marker), else the newest, with the others joined to it. An
input a failed or interrupted run listed (`Entry.Steered`) goes with that
run's request: it is joined when the request is resumed and ends when the
request ended without an answer.

The owner gets a `restarted` marker and an input that quotes the request
and the inputs joined to it, the host's `Config.RecoveryNote` (why the
process stopped, on one line), the failure before the restart if any, and
the latest progress. The input also warns that work done before the restart
may or may not have taken effect, so the owner checks the actual state
before redoing anything. Tool calls the owner's agent left without a result
(a confirmation it still awaited, or a call cut off mid-step) are closed as
interrupted when that input arrives, before it: nothing runs or is asked
again, each result says that a call awaiting approval did not run or that
another call's outcome is unknown, and the activation does not count them
as its tool calls. A confirmation request shown before the restart
is void; if the owner still needs the call, it asks again in a new request.
`SubmitUserConfirm` refuses an answer the host still submits for the void
request when it names the reply before the restart, as it does when the host
sets `ReplyID`, and the new request's own answer still gets through. An
answer with an empty `ReplyID` matches by tool-call ID, so it answers a new
request for a call with the same ID.
A request a Transfer handed to the owner is resumed there like any other, and
the input quotes it. If the owner is gone, the
turn's routing never finished: its request is routed again behind a
`restarted` marker whose dedup key starts with `requeue:` and counts the
restart, the turn's other inputs that
nothing is based on are queued again as Submit would queue them, and one
that something is based on gets a `recovered` marker. The same happens when
the owner is `BackgroundOnly` now. That owner may have worked on the open
requests, so the input of the next one names them and carries the warning
above. An open request whose
entries all precede the newest finished one gets a `recovered` marker and is
not re-run. A run that ends normally always writes its reply, empty when it
had no text and no recorded tool calls, so recovery sees the request
answered. After two restarts of the same
request it gets a `recovered` marker on its newest restart and waits for
the next message, and the inputs that would have joined it get `recovered`
markers too. Every marker has a dedup key of its own, so repeated restarts
are each recorded.

A background task left without a report gets a report saying it did not
finish (`Task.End` is `TaskUnfinished`), which points at its last progress;
the task is never re-run. Recovery cannot tell a task that never started
from one that was running: the log does not record when a task's run
starts. A restored participant re-imports its own entries past its
checkpoint, its live progress included. A participant accepts one
Coordinator at a time: `Coordinator.Close` releases participants that
implement `thread.Releaser`, so a new Coordinator over the reopened log can
bind them again. A graceful `Close` seals a running reply as interrupted
instead of leaving it for recovery.

## Limits

* Repository tests are offline, with scripted participants and scripted
  models. The live evaluations cover planned switches with one local 8K model
  (`Qwen3.5-4B`) and two cloud models, called without streaming. With the
  transfer, assign and report tools on, no lead over a summary handoff has
  been shown; see [Evidence](design/main-thread.md#17-evidence).
* One Coordinator process per log; `FileStore` takes no file lock and keeps the
  whole log in memory.
* Some state grows with the session: settled tasks stay in the Coordinator's
  task table, the usage ledger keeps every call, and an agent's fan-out is
  bounded only by its iteration limit at each assign depth. Imports and
  routing read the log from the start, so each step costs time linear in
  its length.
* The Coordinator does not persist which peer summary a participant holds;
  after a restart the next clear decides from the log.
* Resuming a request after a restart cannot tell which of its tool calls took
  effect; the resumed owner is told to check the actual state.
* A settle failure after a normal end (a note or a checkpoint the participant
  could not save) is logged; the Coordinator reports end errors only for
  failed ends.
* **Evaluation to do: local compression.** The edge compacts synchronously
  in its reply loop. Whether an asynchronous, continuously updated summary
  (the style the cloud's own notes follow) is stable enough on a weak local
  model has not been evaluated; compare the two on task correctness and
  cloud cost before changing the edge's default.
* The cloud's own notes are scheduled at the end of each reply, so a long
  tool-heavy reply can reach the compaction line before its notes are due,
  and the agent then compresses synchronously.
* A provider that reports no usage shows up as unknown usage for the model
  calls of a reply: the agent's per-call event reports zeros then, and a
  participant records all-zero counts as unknown. Compactions between
  activations are counted less exactly. An `AgentParticipant` records the
  usage of the compactions since its last reply as one `compaction` entry
  at its next reply, and nothing for a compaction whose provider reported
  no usage. A `TeamParticipant` records each compaction that changed the
  context as one call of unknown usage.
* The loop bridge (`UnifiedAgentRunner.LoopOptions`) cannot hand the
  foreground over or ask the user; use the Coordinator.
* No privacy boundary: the cloud reads the edge's entries, briefs, reports
  and recorded tool outputs, and a hosted classifier reads the query, plus
  the peer summary and recent entries with `route.Config.IncludeHistory`.
  Do not give the edge data that must stay on the device. Untrusted tool
  output is not tracked either: nothing gates a write after a web fetch
  beyond the host's permission rules.
