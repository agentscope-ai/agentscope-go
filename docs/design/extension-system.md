# Extension system (RFC #315 B11) — design

Status: proposed first version (bounded, additive). Package: `pkg/agentscope/hub`.

## Goal

One git repository installs a coherent bundle of **commands + hooks + MCP server
configs + skills** ("an extension"), instead of the single-item installs offered
by `SkillHub`, `MCPHub` and `ClawHub`. The bundle is versioned, updatable from
its recorded source, and removable as a unit.

## Manifest: `extension.json`

A JSON document at the repository root:

```json
{
  "name": "deploy-kit",
  "version": "1.2.0",
  "description": "Deployment helpers",
  "commands": [
    {"name": "deploy", "path": "commands/deploy.md", "description": "Run a deploy"}
  ],
  "hooks": [
    {"event": "pre_tool", "path": "hooks/guard.sh"}
  ],
  "mcp_servers": [
    {"name": "filesystem", "path": "mcp/filesystem.json"}
  ],
  "skills": [
    {"path": "skills/deploy-checklist"}
  ]
}
```

Field rules (`ParseExtensionManifest` + `Validate`):

- `name` is required and must be a lowercase slug `[a-z0-9][a-z0-9._-]*` with no
  trailing dot, no Windows reserved device name (`CON`, `NUL`, `COM1`…), and not
  `.git`. It becomes the bundle directory name, so the same rules apply to
  command and MCP server names. The reserved-name check uses the stem before
  the first dot, because Windows reserves `con.txt` just like `con`.
- `version` is required (free-form string; compared for records, not ordered).
- Every `path` is repository-relative and validated with **slash semantics**:
  `path.Clean(path) == path`, no leading `/`, no `\` on any host OS (it is a
  separator on Windows and a literal byte on Linux — both rejected), no
  drive/UNC prefix, no `.`/`..`/`.git` components. `path.Clean` is used instead
  of `filepath.Clean` so nested paths validate identically on Windows CI;
  conversion via `filepath.FromSlash` happens only at filesystem join time.
- Names and paths are unique within each kind; at least one component is
  required.
- `skills[].path` must point at a directory containing `SKILL.md`. `Validate`
  checks the path shape; the directory and regular-file `SKILL.md` requirements
  are enforced at install time against the cloned repository.
- `hooks[].event` is a free-form label (e.g. `pre_tool`, `post_tool`,
  `session_start`). This version **copies hook files; it never executes them**.
  Wiring hooks into the agent lifecycle is deferred.
- `mcp_servers[].path` points at a JSON config file. The installer copies and
  JSON-validates it; launching servers is deferred to the host.

## Layout and records

`ExtensionInstaller{Root, Skills, AgentID}` installs into `Root/<name>/`:

```
Root/
  deploy-kit/
    extension.json          copy of the manifest
    commands/deploy.md      declared files, original relative layout
    hooks/guard.sh
    mcp/filesystem.json
    skills/deploy-checklist/SKILL.md
    install.json            provenance record
```

`install.json` records `{manifest, source, ref, commit, installed_at,
skills: [{name, dir}]}` — the full manifest is nested under `manifest`, and each
skill entry's `name` is the frontmatter name while `dir` is the directory
basename. It is written with `internal/fsutil.WriteFileAtomic`.
Lifecycle removal uses `skill.Store.RemoveDir` (directory identity), not
frontmatter-name matching, so a user skill that happens to share a frontmatter
name is never removed by mistake.

When `Skills` (a `*skill.Store`) is set, each bundled skill directory is also
registered into the store partition `AgentID` via `AddDir`, making it loadable
by the skill manager. With no store, the bundle is still self-contained.

## Git handling

- Accepted sources: `https://` URLs, `file://` URLs, or an existing local
  directory (converted to an absolute `file://` URL so the same transport and
  `--depth` behavior apply; the conversion escapes spaces and non-ASCII via
  `url.URL`). Anything else — other schemes, `ext::` transports,
  dash-leading strings — is rejected before any process starts.
- `ref` (optional branch or tag) must match `[A-Za-z0-9._/-]+`, with no leading
  `-`/`/`, no `..`, no `@{`, no trailing dot or `.lock` suffix. Commit-SHA
  refs are deferred (shallow clones cannot resolve them).
- Invocation: `git clone --quiet --depth 1 [--branch <ref>] -- <source> <staging>`
  with `GIT_ALLOW_PROTOCOL=https:file` and `GIT_TERMINAL_PROMPT=0`. The `--`
  separator plus input validation prevents option injection; the protocol
  allowlist prevents `ext::`-style command execution.
- The installed commit is recorded via `git rev-parse HEAD` in the staging copy.
- Submodules, private-repo authentication and signature verification are
  deferred.

## Symlink and traversal defense

Textual path validation is not enough: a hostile repository can ship
`commands/x.md` as a symlink to a private file. Before copying any declared
file, every path component from the repository root is `Lstat`-checked;
symlinks, `.git` components and non-regular files are rejected. The
`extension.json` manifest itself goes through the same component check and
must be a regular file, so a symlinked manifest cannot read content from
outside the clone.

For skill directories the check goes deeper: `skill.CheckRegularTree` walks the
whole declared subtree with `Lstat` semantics and rejects **any** symlink or
non-regular entry, and `SKILL.md` must be a regular file before it is parsed or
copied. This closes three holes: a symlinked `SKILL.md` exfiltrating private
content into the bundle, a symlinked `SKILL.md` being silently dropped by
`skill.copyDir` (which would record a broken skill as imported), and the
record's frontmatter name being read through a symlink. The hub's bundle copier
rejects symlinks outright rather than dropping them; `skill.copyDir` keeps its
existing drop behavior for direct store users. The same guards protect
`skill.ImportClaudePlugin`: `plugin.json` and its `.claude-plugin` directory
are `Lstat`-checked (a symlinked manifest directory is a structural error), and
the `commands` and `skills` folders are `Lstat`-checked before reading, with a
symlinked folder recorded as skipped, never followed.

## Lifecycle and concurrency

- `Install(ctx, source, ref)`: clone → parse/validate manifest → materialize the
  bundle in a `.staging-*` directory **under `Root`** (same filesystem, so the
  final rename is atomic), writing `install.json` into staging → register
  skills → rename into `Root/<name>`.
  Failures roll back: registered skills are removed via `RemoveDir`, staging is
  removed, and errors are joined. A pre-existing destination (even an empty
  directory) is `ErrExtensionExists`.
- `Update(ctx, name)`: re-clone the recorded `source`/`ref`, validate that the
  manifest name matches, build the new bundle in staging, swap recorded skill
  directories (`RemoveDir` old → `AddDir` new), then swap the bundle directory
  (old → trash → remove). A failed skill swap removes partially added new
  skills and re-adds the old ones from the still-present old bundle
  (best-effort, joined errors). A failed validation or clone leaves everything
  untouched.
- `Remove(ctx, name)`: remove recorded skill directories (`ErrNotFound`
  tolerated) and the bundle directory.
- `List`/`Get` read `install.json` records; dot-prefixed entries (staging,
  `.trash-*`) are invisible, and transient absence mid-swap is tolerated.

All mutating operations serialize on an **in-process per-root mutex** (the same
pattern as `skill`'s root locks; the installer normalizes its lock key with
`filepath.Abs` + `EvalSymlinks` so aliased roots share one lock, while the skill
store keys its locks by the raw root string), so `Install`/`Update`/`Remove`
cannot interleave on one root. Skill registration itself takes the skill store's root lock inside
`AddDir`/`RemoveDir`; the installer never holds that lock itself. Cross-process
locking and crash reconciliation are out of scope: a crash mid-swap can leave a
trash directory or a record naming missing skills; recovery is manual (remove
the bundle, re-install). This limit is documented, not hidden.

## Relationship to existing hubs

The extension installer is additive: `Hub`, `Registry`, `SkillHub`, `MCPHub`,
`ClawHub` and `GitHubMCPRegistry` are unchanged. An extension's skill component
reuses `skill.Store.AddDir`; a future revision may resolve `mcp_servers` entries
through `MCPHub`-style configs. Upstream Python AgentScope has no extension
bundle equivalent at the time of writing (its `skill` module provides base
loading only), so this is a Go-first design; the manifest deliberately mirrors
the shape of Claude-style plugin bundles (commands/hooks/MCP/skills) without
copying their runtime.

## Deferred

- Hook execution engine and lifecycle event wiring.
- MCP server launch/registration from bundled configs.
- Commit-SHA refs, submodules, authenticated sources, signature verification.
- Cross-process install locking and crash reconciliation.
- Registry/browse UI for extensions.

## Testing

Manifest validation is table-tested without git. Install/update/remove/list run
against temporary local git repositories over `file://` (skipped when git is
unavailable), including: hostile `ext::`/dash sources rejected before exec,
symlinked declared files and skill directories rejected, duplicate installs,
invalid updates leaving the old bundle intact, concurrent
`Update`/`Install`/`Remove`, and skills whose frontmatter name differs from
their directory basename.
