# Daytona workspace

`workspace.NewDaytonaWorkspace` attaches to an existing Daytona sandbox through
the lifecycle API and its toolbox service. It uses Go's HTTP client without an
additional SDK dependency.

```go
ws, err := workspace.NewDaytonaWorkspace(workspace.DaytonaConfig{
    BaseURL:      "https://app.daytona.io/api",
    SecretAPIKey: model.NewSecretStr(os.Getenv("DAYTONA_API_KEY")),
    WorkspaceID:  "my-sandbox", // Sandbox ID or name.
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

This fragment assumes imports for `fmt`, `os`, and the module's `model` and
`workspace` packages, a caller-owned `ctx`, and an enclosing function returning
an error.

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
sandboxes, expose a `Close` method, or manage auto-stop, auto-pause or TTL
lifetime settings. Sandbox lifetime remains provider-managed.

References inspected on 2026-12-24:

- [Daytona API OpenAPI](https://www.daytona.io/docs/openapi.json)
- [Daytona Toolbox OpenAPI](https://www.daytona.io/docs/toolbox-openapi.json)
- [Daytona Go SDK guide](https://www.daytona.io/docs/en/go-sdk.md)
- [Daytona API keys](https://www.daytona.io/docs/en/api-keys.md)
- [File system operations](https://www.daytona.io/docs/en/file-system-operations.md)
- [Process and code execution](https://www.daytona.io/docs/en/process-code-execution.md)

Local protocol fixtures exercise this contract; no live Daytona credentials were
used to validate it.
