# OpenSandbox workspace

`workspace.OpenSandboxWorkspace` uses the OpenSandbox lifecycle service and
its discovered execd service. It requires no SDK dependency.

```go
ws, err := workspace.NewOpenSandboxWorkspace(workspace.OpenSandboxConfig{
    BaseURL: "http://localhost:8080/v1",
    APIKey: os.Getenv("OPEN_SANDBOX_API_KEY"),
    Image: "ubuntu:22.04",
    WorkDir: "/tmp", // Must already exist in the image.
})
if err != nil {
    return err
}
defer ws.Close()
result, err := ws.Execute(ctx, "printf hello")
if err != nil {
    return err
}
_, err = os.Stdout.WriteString(result.Stdout)
return err
```

The snippet assumes imports for `os` and
`github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/workspace`, an existing
`ctx`, and an enclosing function returning an error. A bare host BaseURL gets
`/v1` appended; an explicit path
is used as supplied.

Creating a sandbox requires exactly one of `Image` or `Template`. `Template`
now names an upstream `templateId` (a native fast-sandbox template), rather than
the old custom gateway's `template` parameter. Image creation defaults to
`tail -f /dev/null` and resource limits of 500m CPU and 512Mi memory. Set
`Entrypoint` and `ResourceLimits` to override these defaults. A new sandbox is
created with a 30-minute `Lease` by default (sent as creation `timeout`), which
is a behavior and cost change from the previous fixed 600 seconds. Before each
file or command operation, managed workspaces renew when due through
`POST /sandboxes/{sandboxId}/renew-expiration` with an absolute future
`expiresAt`. `RenewInterval` defaults to `Lease/2`; positive leases must be whole
seconds and at least two seconds, and intervals must be at least one second and
shorter than the lease. Set `Lease: -1` to omit the creation timeout and leave
provider lifetime unmanaged. Confirmed renewal 404/410 returns
`workspace.ErrLeaseLost` and stops operations; renewal 400/401/403 remain
terminal errors; transient renewal failures schedule an earlier retry while
allowing the current operation. Cancellation does not mark the lease lost, and
file-operation 404s remain ordinary file errors. There is no background
heartbeat or mid-command renewal, so an idle gap or command longer than the
lease can still expire. Supplying `SandboxID` attaches without creating a
sandbox or managing its lifetime; a positive `Lease` is rejected for attached
workspaces.

`WorkDir` defaults to `/home/user` and must exist in the selected image. Relative
file paths resolve against it, and commands receive the same directory as
`cwd`. Absolute paths remain absolute; this is not a filesystem jail.
`CommandTimeout` defaults to 60 seconds and is sent to execd in milliseconds.
The local command deadline includes endpoint discovery and response draining.
If the caller cancels or its deadline expires after execd reports a command ID
and before the terminal event, the workspace asks the same endpoint to
interrupt that command. It waits up to two seconds for this best-effort
request and returns the caller's context error. The command can continue
until its own timeout if the ID is missing or the interrupt fails.

The lifecycle API receives `OPEN-SANDBOX-API-KEY`. Each operation discovers port
44772 and forwards the returned endpoint headers to execd, without copying the
lifecycle API key. Endpoint URLs without a scheme inherit the lifecycle URL's
scheme. HTTP redirects are rejected to avoid forwarding credentials.
File uploads send a JSON file named `metadata` followed by the binary `file`
part. Downloads return raw bytes. Command streams accept both SSE `data:`
fields and execd's unprefixed JSON objects, one per line. A terminal event
is required in either format. Nonzero process exits are returned in
`ExecResult.ExitCode`. Transport failures, malformed command events and process
startup failures return errors. The adapter also supports older execd versions
that omit the success exit code and encode nonzero exit codes in `error.evalue`.

Responses and accumulated command output are limited to 32 MiB. The shared SSE
reader rejects individual event lines over 1 MiB. There is no automatic readiness
polling or retry: an unavailable execd endpoint returns an error. **Close deletes
the sandbox even if it was attached by SandboxID**, preserving the previous
ownership contract; call it only when deletion is intended.

This replaces the previous custom JSON gateway protocol; deployments using that
protocol must migrate to the upstream lifecycle and execd services. In
particular, callers that previously omitted a creation source must now provide
`Image` or a native `Template`. Snapshot creation and signed endpoint URLs are
not supported by this adapter.

Protocol references (OpenSandbox revision `db4c8a3d0c20`, Python AgentScope
revision `98397c2738ba`):

- [OpenSandbox lifecycle specification](https://github.com/alibaba/OpenSandbox/blob/db4c8a3d0c20003c953d381abbc0cac1e79afe16/specs/sandbox-lifecycle.yml)
- [OpenSandbox execd specification](https://github.com/alibaba/OpenSandbox/blob/db4c8a3d0c20003c953d381abbc0cac1e79afe16/specs/execd-api.yaml)
- [Python AgentScope backend](https://github.com/agentscope-ai/agentscope/blob/98397c2738baf0b47fd79af0d30745758fc9578a/src/agentscope/workspace/_opensandbox/_opensandbox_backend.py)

Python delegates to the OpenSandbox SDK. Go implements the wire protocol with
standard HTTP and the existing internal SSE helper, avoiding a new SDK dependency.
Local protocol fixtures exercise this contract; they are not live-provider tests.
