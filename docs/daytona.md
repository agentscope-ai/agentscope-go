# Daytona workspace

`workspace.NewDaytonaWorkspace` attaches to an existing Daytona sandbox through
the lifecycle API and its toolbox service. It uses Go's HTTP client without an
additional SDK dependency.

```go
ws, err := workspace.NewDaytonaWorkspace(workspace.DaytonaConfig{
    BaseURL:      "https://app.daytona.io/api",
    SecretAPIKey: model.NewSecretStr(os.Getenv("DAYTONA_API_KEY")),
    WorkspaceID:  "my-sandbox", // Sandbox ID or name.
    Lease:        30 * time.Minute, // Optional; zero leaves lifetime unmanaged.
})
if err != nil {
    return err
}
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

This fragment assumes imports for `fmt`, `os`, `time`, and the module's `model`
and `workspace` packages, a caller-owned `ctx`, and an enclosing function
returning an error.

`BaseURL` is the lifecycle API base URL; Daytona Cloud uses
`https://app.daytona.io/api`. `WorkspaceID` may be a sandbox ID or name. The
constructor calls `GET /sandbox/{idOrName}` and stores the returned `id` for
toolbox requests. The toolbox base URL comes from the sandbox's
`toolboxProxyUrl` field, with `GET /sandbox/{id}/toolbox-proxy-url` as a
fallback when the field is absent. Requests to both services use the API key as
a Bearer token. Redirects are rejected so the key is not forwarded; JWT and
organization-header authentication are not configurable.

Commands use `POST {toolboxProxyUrl}/{sandboxID}/process/execute`. The response
has a single `result` string and an exit code: `ExecResult.Stdout` receives that
result and `ExecResult.Stderr` is empty. `CommandTimeout` defaults to 30 seconds,
is sent as the process `timeout` in seconds, and is also the HTTP client timeout.
The provider default is 10 seconds when that request field is omitted. Nonzero
command exits remain `ExecResult` values; transport and malformed-response
failures are returned as errors.

Files use the toolbox routes: listing is `GET /files?path=...`, downloading is
`GET /files/download?path=...`, uploading is multipart
`POST /files/upload-v2?path=...` with a `file` part, and removal is
`DELETE /files?path=...`. The previous adapter used separate `/workspace/...`
routes and `stdout`/`stderr` response fields, which the current Daytona API no
longer serves. Relative paths resolve against `/home/daytona`; absolute paths remain
absolute. This is not a filesystem jail. Non-successful responses are returned
as errors, and response bodies are limited to 32 MiB.

This adapter attaches to an existing sandbox. It does not create or delete
sandboxes or expose a `Close` method.

`Lease` is opt-in for attached sandboxes: `0` or `-1` leaves provider lifetime
unmanaged. A positive lease must be whole minutes and at least two minutes;
`RenewInterval` defaults to `Lease/2` and must be at least one minute and less
than the lease. On construction, a managed workspace reads `autoStopInterval`,
`autoPauseInterval` and `autoDestroyAt` from the sandbox. If auto-pause is
disabled and the current auto-stop interval is finite and shorter than the
lease, it is raised once to the lease in minutes. A disabled auto-stop (`0`,
meaning infinite), an auto-pause workspace, and an interval already at or above
the lease are left alone. The previous auto-stop value is not restored.

If `autoDestroyAt` is present, workspace operations renew when due through
`POST /sandbox/{sandboxId}/ttl/{ttlMinutes}` using the lease length, but only
when `now + Lease` would extend the stored deadline. If no TTL exists, nothing
is renewed. There is no TTL write during construction. Renewal 404/410 returns
`workspace.ErrLeaseLost` and stops operations; 400/401/403 remain terminal
errors; transient failures schedule an earlier retry while allowing the current
operation. Cancellation does not mark the lease lost, and file-operation 404s
remain ordinary file errors. There is no background heartbeat or mid-command
renewal: an idle gap or command longer than the lease can still outlive the
sandbox, and whether raw toolbox activity resets the provider's idle auto-stop
timer was not verified live. The previous auto-stop and TTL values are never
restored.

References inspected on 2026-12-25:

- [Daytona API OpenAPI](https://www.daytona.io/docs/openapi.json)
- [Daytona Toolbox OpenAPI](https://www.daytona.io/docs/toolbox-openapi.json)
- [Daytona Go SDK guide](https://www.daytona.io/docs/en/go-sdk.md)
- [Daytona API keys](https://www.daytona.io/docs/en/api-keys.md)
- [File system operations](https://www.daytona.io/docs/en/file-system-operations.md)
- [Process and code execution](https://www.daytona.io/docs/en/process-code-execution.md)

Local protocol fixtures exercise this contract; no live Daytona credentials were
used to validate it.
