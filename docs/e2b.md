# E2B workspace

`workspace.NewE2BWorkspace` creates an E2B sandbox through
`https://api.e2b.app/v2/sandboxes`. File and command operations use the sandbox's
envd service rather than the former lifecycle `/files` and `/commands` routes.
The implementation uses Go's HTTP client and Connect JSON framing, without an
additional SDK dependency.

```go
ws, err := workspace.NewE2BWorkspace(ctx, workspace.E2BConfig{
    SecretAPIKey: model.NewSecretStr(os.Getenv("E2B_API_KEY")),
    Template: "base",
})
if err != nil {
    return err
}
defer ws.Close(context.Background())
result, err := ws.Execute(ctx, "printf hello")
if err != nil {
    return err
}
if result.ExitCode != 0 {
    return fmt.Errorf("sandbox command exited with %d", result.ExitCode)
}
_, err = os.Stdout.WriteString(result.Stdout)
return err
```

This fragment assumes imports for `context`, `fmt`, `os`, and the module's
`model` and `workspace` packages, a caller-owned `ctx`, and an enclosing function
returning an error. Production callers should handle `Close` failures as well.

`Template` defaults to `base`. The template must supply envd version 0.3.0 or
newer, a `user` account, `/home/user`, and `/bin/bash`. File operations explicitly
select `user`; commands use `/bin/bash -l -c` with `/home/user` as their working
directory and closed stdin. Relative file paths resolve using the same user's
home. This is not a path confinement mechanism.

`Timeout` retains its existing meaning: a whole HTTP request timeout, five
minutes by default. Sandbox lifetime is separately controlled by `Lease` (default 30 minutes) and
`RenewInterval` (default half the lease). Set `Lease: -1` to leave the provider
lifetime unmanaged. Positive leases must be whole seconds and at least two
seconds; renewal intervals must be at least one second and shorter than the
lease. This changes the default created lifetime and may increase cost. `Close(ctx)` deletes the
sandbox. Before each file or command operation, managed workspaces renew when due.
Concurrent operations share one renewal. Provider 404/410 returns `ErrLeaseLost`
and stops operations; 400/401/403 remain terminal errors. Transient failures
schedule an earlier retry while allowing the current operation. Cancellation
does not mark the lease lost. File-operation 404s are not lease loss.

There is no background heartbeat or mid-command renewal: an idle gap or command
longer than the lease can still expire. Set the lease accordingly. Provider
runtime limits still apply; the workspace is never automatically recreated.

The lifecycle API receives the account API key in `X-API-Key`. The returned
`envdAccessToken` is used only for sandbox requests. The default E2B route is
`https://sandbox.e2b.app` with `E2b-Sandbox-Id` and `E2b-Sandbox-Port: 49983`.
Other returned domains use `https://49983-<sandboxID>.<domain>`. Custom deployments
can override `APIBaseURL` and `EnvdBaseURL` with compatible HTTP(S) endpoints;
the lifecycle URL should not include `/v2`, since deletion remains unversioned.
Redirects are rejected to avoid forwarding credentials.

Files use raw downloads and multipart uploads. Their URLs carry the upstream
`v1_` SHA-256 signature over path, operation, user and envd token; signed URLs
must be treated as credentials. Listing and removal use unary Connect JSON
RPCs. E2B removal may remove directories recursively, so pass only intended
paths. Process output is base64-decoded from the Connect stream. A successful
transport requires a process start, a process end and a clean Connect trailer;
nonzero exit codes remain `ExecResult` values. Truncated or malformed streams,
RPC errors and startup failures are returned as errors, without automatic replay.

If a command stream fails after its process ID is received, the adapter attempts
a bounded SIGKILL request using a separate five-second cleanup context. A cleanup
failure is included in the returned error. This is best effort: cancellation
before the PID arrives cannot identify the process, and killing a process does
not establish that all descendants exited. HTTP cancellation alone must not be
considered proof that remote work stopped. Invalid setup metadata after creation
also triggers a bounded sandbox deletion attempt.

Response bodies, individual Connect frames and accumulated command output have
a 32 MiB limit. Compressed Connect envelopes are not supported and are not
advertised. There is no automatic readiness polling or recovery after sandbox
expiry. No live E2B credentials are required by the local protocol tests; those
tests do not prove compatibility with a deployed provider.

References inspected at E2B revision `9012acf1c781`:

- [Official creation and lifecycle calls](https://github.com/e2b-dev/E2B/blob/9012acf1c7816512a677ce4deb9b99c4f4acdf7f/packages/js-sdk/src/sandbox/sandboxApi.ts)
- [Official file signatures](https://github.com/e2b-dev/E2B/blob/9012acf1c7816512a677ce4deb9b99c4f4acdf7f/packages/js-sdk/src/sandbox/signature.ts)
- [Filesystem RPC schema](https://github.com/e2b-dev/E2B/blob/9012acf1c7816512a677ce4deb9b99c4f4acdf7f/spec/envd/filesystem/filesystem.proto)
- [Process RPC schema](https://github.com/e2b-dev/E2B/blob/9012acf1c7816512a677ce4deb9b99c4f4acdf7f/spec/envd/process/process.proto)
- [Python AgentScope E2B backend](https://github.com/agentscope-ai/agentscope/blob/f6154fab1e111ac70094cab3ed965cbcdfb6c496/src/agentscope/workspace/_e2b/_e2b_backend.py)

Python AgentScope delegates to the E2B SDK and converts command-exit exceptions
into results. Go implements only the wire operations required by `Workspace` and
returns nonzero exits directly, keeping its existing public method signatures.
