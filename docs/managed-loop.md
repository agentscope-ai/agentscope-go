# Managed loop

The experimental `managedloop` package runs agents on a server that can restart
at any time. It implements the interface that
[issue #337](https://github.com/agentscope-ai/agentscope-go/issues/337) settled,
for plain agents. [Not implemented yet](#not-implemented-yet) lists the rest.

`ManagedLoop` has five calls: `Run`, `Stop`, `Summarize`, `Log` and `Open`.
`Server` implements them in one process. `Guard` puts access rules in front of a
`Server`, for callers that a connection layer has signed in. The protocol of the
connection layer is not part of the package.

## Use

```go
server, err := managedloop.NewServer(managedloop.Config{
    Store: managedloop.NewMemoryStore(),
    Agents: []managedloop.Agent{{
        Name:   "ops",
        Prompt: "You operate a service.",
        Model:  chatModel,
        Tools: func(ctx context.Context, s managedloop.Session) ([]tool.Tool, error) {
            return toolsFor(s.ID), nil
        },
        MaxTokens: 200_000,
    }},
})

res, err := server.Run(ctx, "session-1", "run-1", managedloop.Request{
    Agent: "ops",
    Input: []*message.Msg{message.UserMsg("ann", "Deploy it.")},
})
```

`Run` returns when the run has ended (`res.End` is set) or when it needs the
caller. Then the caller runs the tools in `res.Calls`, or decides about the calls
in `res.Asks`, and calls `Run` again with the same key and `Results` or
`Confirm`. [ExampleServer](../pkg/agentscope/managedloop/example_test.go) is a
complete program.

An agent without `Permissions` asks about most tool calls. For unattended work,
give it rules of its own.

## How it works

**The log is the only state.** Each session is one append-only log. Before an
agent goes on, the loop writes what happened: each finished model answer, a line
before each server tool starts, and each result. The conversation, the plan, the
permission grants, the budget and everything in a `Response` come from the log.
A pause, a restart and the answer of a caller all continue in the same way: the
loop builds the agent's state from the log and resumes the reply.

So after a crash, the loop repeats only a model call whose answer is not in the
log. A tool call that had started and has no result gets the result "outcome
unknown". The loop never starts it a second time.

**One owner writes.** `Store.Claim` gives a server a new owner number, and the
store refuses a line with an older one. A server notices that it has lost a
session at its next write or call, and within about ten seconds while a call
waits. The calls that wait on it then return an error that wraps `ErrNotOwner`.
The next `Run` with the same key, on any server, continues and takes the session
over. So send the calls for one session to one server.

**Runs take turns.** They run in the order in which they came. A paused run keeps
its turn. `Stop` cancels the running tool, and the next run waits until the tool
has returned, also if it ignores the cancellation.

**Steering.** With `Request.Steer`, a waiting run is input that the open run may
take right before its next model call. The end entry of the waiting run, with
`TakenBy`, is the record of it, and it is in the log before the model sees the
input. If the open run ends first, the waiting run has its own turn.

**Links.** A text longer than `Config.MaxContent` is cut, in a `Response` and in
a `LogEntry`. The link names the session, the entry and the text in it, so it
always gives the same content. `Open` refuses a link of another session.

## Access

`Server` trusts its callers. `Guard` refuses a caller who is not signed in with
`ErrNotSignedIn`, and a caller who may not use the session with `ErrNotAllowed`.
A refused call writes nothing and returns nothing of the session.

`Access.MayUse` decides about sessions that callers start by themselves. A
session with `From` belongs to the session where its chain of `From` began, and
only that one is checked. Whoever may use it can read the log of the background
session, open its links and answer its questions. Nobody else can.

## A Store of your own

`MemoryStore` keeps its logs as long as the process lives. For anything that has
to survive a restart of the process, implement `Store` on a database: three
calls, `Claim`, `Append` and `Read`. `Append` has to check the owner number and
write all of its lines in one transaction. Without lines it only checks the
number.

## Where the issue leaves room

This version reads the open points as follows:

- A paused run that waits for its turn also blocks the runs behind it.
- Input with `Steer` whose caller has gone is paused, so the open run does not
  take it.
- A taken run brings only its `Input`. The open run keeps its own tools, because
  its caller could not run those of another one. The taken run's `Tools` are
  dropped.
- When an agent has used all its steps, its last model call only sums up. It
  takes no input; the waiting run has its own turn after it. If that call fails,
  `End` is still `exceed_max_iters`, and `Error` says why there is no summary.
- `Stop` for a run that nobody has started writes only the end of that run. The
  session has not started yet, so the first real run can still set `From`.
- `Summarize` for a run whose input was taken covers the conversation up to the
  end of the run that took it.
- The budget (`Agent.MaxTokens`) counts input and output tokens. It is checked
  before each model call, so a run can exceed it by one call. Then it ends with
  `End` `error` and a text in `Error`. A failed model call ends a run in the same
  way, after the retries in `Agent.ModelConfig`; to try again, use a new key.
- The server does not ask about a tool that the caller runs, because the caller
  checks its own tools. Deny and ask rules of the agent still apply to it.
- `Calls` has the open calls that directly follow each other. Questions come one
  at a time.
- `Confirm` answers only a question that was in `Asks`; for any other call it is
  ignored. A refusal is final: a later grant does not revive the call. After an
  approval with another input, the model sees the input that was approved.
- When a tool reports that a path is outside its workspace, the model sees the
  error. The loop does not offer to widen the workspace, because the call would
  have to start again.
- `Input` with a system message, a tool call, a tool result or thinking is
  refused.
- A provider can use an ID for a tool call again. The loop then gives the call a
  new ID, so that IDs are unique in the session.
- A session with `From` starts from a summary of the runs that had ended there
  when its first `Run` came. Making it is the first step of the first run that
  has its turn, and counts for the usage and the budget of that run. If it fails,
  `Run` returns the error, and the next call tries again.
- Of `Agent.ModelConfig`, only the retries hold for summaries. The fallback model
  and the thinking do not.
- `UsageComplete` is false when a model call or the summary for `From` failed or
  was cut off. The loop does not see the retries inside a call that
  `Agent.ModelConfig` makes, so their tokens are missing without a sign.
- A run can end while a call has no result, for example because a new server has
  a tool with the name of the caller's. The call then gets a result that says so,
  because providers refuse a conversation with an open call.
- With `Guard`, a caller needs access to the ID of a new session, and to the
  session in `From`.
- `Outcome` is in the `Response`, but `LogEntry` has no field for it.

## Not implemented yet

- Goals and workflows as registered agents, and `LogEntry.Agent`.
- Background agents that an agent starts with a tool: the `ask` entries and their
  time limit. A caller can start a background session with `From`.
- Worktrees for sessions that write at the same time, and files that an agent
  shares through a link.
- Compaction of a long conversation. The context grows until the provider refuses
  it; then `UnifiedAgent` shortens it for that request. That does not count the
  tokens of the shortening, and `UsageComplete` is false. A summary does not
  shorten anything: `Summarize`, and the first run of a session with `From`, fail
  if the conversation is larger than the model's context window.
- Deleting a session.
- A `Store` that survives the process.
- The connection layer, and the proxy that connects
  [Main Thread](main-thread.md) to it.
- Data in tool results is in the log, but it is neither cut nor linked. The same
  holds for the metadata of a result. The metadata of a `tool.StreamingTool` is
  not in the log.

## Tests

```bash
go test -race -count=1 ./pkg/agentscope/managedloop
```

The tests use a fake model and `MemoryStore`. `steer_test.go` and
`guard_test.go` hold the tests that section 10 of the issue asks for.
`TestCrash_AtEveryLine` stops the server after every single write of a run and
continues on another one. No live provider was used.
