package tool

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/sandbox"
)

// SandboxCapabilities describes the side effects a tool may cause, independent
// of any particular input. Declarations are conservative upper bounds: a tool
// that MAY spawn OS processes declares Exec even if some inputs do not, and a
// tool whose subprocesses or host-injected functions may reach the network
// declares Network. Write means the tool may mutate the filesystem; per-input
// write detection still uses CheckReadOnly.
type SandboxCapabilities struct {
	// Exec reports that the tool may spawn OS processes (shells, ripgrep,
	// language servers) or cause them to be spawned (subagents).
	Exec bool
	// Network reports that the tool may perform network I/O, directly or via
	// a host-injected function or subprocess.
	Network bool
	// Write reports that the tool may mutate the filesystem.
	Write bool
}

// SandboxCapabilityDeclarer is an optional interface tools implement to declare
// their capabilities to CheckSandboxPolicy. Tools that declare nothing are
// treated as capable of anything (fail-closed) under restrictive policies:
// AllowExec=false and NetDisabled deny them, FSReadOnly denies non-read-only
// calls, and FSWorkspaceOnly denies writes it cannot verify. This includes
// host-side external/MCP tools; hosts opt such tools in by implementing this
// interface. Wrapper tools must re-declare the capabilities of what they wrap.
//
// Declarations are a trust contract for in-process tool code, not a defense
// against malicious tools: a tool that lies about its capabilities can still
// misbehave. Kernel-level confinement is the job of a sandbox.Sandbox backend.
type SandboxCapabilityDeclarer interface {
	SandboxCapabilities() SandboxCapabilities
}

// builtinCapabilities declares capabilities for the built-in tools by concrete
// type — never by name, so a custom tool merely named "Bash" or "Read" gains no
// built-in trust. Keep this table in sync with the built-in implementations.
func builtinCapabilities(t Tool) (SandboxCapabilities, bool) {
	switch t.(type) {
	case *bashTool, *shellTool, *shellStdinTool, *lspTool, *spawnTool:
		// Shells and arbitrary subprocesses (language servers, subagents with
		// their own toolkits) can also reach the network and write files.
		// Spawn's subagent does not inherit the policy yet, so it is treated
		// as fully capable.
		return SandboxCapabilities{Exec: true, Network: true, Write: true}, true
	case *grepTool:
		// Grep may invoke ripgrep; it never writes.
		return SandboxCapabilities{Exec: true}, true
	case *writeTool, *editTool, *multiEditTool, *applyPatchTool, *notebookEditTool:
		return SandboxCapabilities{Write: true}, true
	case *webFetchTool, *webSearchTool, *compressContextTool:
		// web_search and compress_context reach the network through
		// host-injected functions (SearchFunc / CompressFunc model calls).
		// Consequence: NetDisabled denies model-initiated compaction via
		// compress_context even though the agent's own model calls continue;
		// hosts needing compaction under NetDisabled can register their own
		// tool declaring a local-only CompressFunc.
		return SandboxCapabilities{Network: true}, true
	case *readTool, *globTool, *askUserTool, *updatePlanTool,
		*contextRemainingTool, *resetToolsTool,
		*taskCreateTool, *taskGetTool, *taskListTool, *taskUpdateTool,
		*scheduleCreateTool, *scheduleDeleteTool, *scheduleListTool, *scheduleViewTool:
		// In-process state or file reads only. Schedule/task tools store
		// records; any later execution happens through the host's own
		// runner, outside this call.
		return SandboxCapabilities{}, true
	}
	return SandboxCapabilities{}, false
}

// toolCapabilities returns the capability declaration for t: the optional
// interface first, then the built-in type table, then undeclared.
func toolCapabilities(t Tool) (SandboxCapabilities, bool) {
	if d, ok := t.(SandboxCapabilityDeclarer); ok {
		return d.SandboxCapabilities(), true
	}
	return builtinCapabilities(t)
}

// CheckSandboxPolicy reports whether a tool call violates the given sandbox
// policy. It returns a human-readable denial reason, or the empty string when
// the call is acceptable. A nil policy allows every call.
//
// This is the single policy-decision routine shared by the Orchestrator
// pipeline and the UnifiedAgent default reply path, so both enforce identical
// rules. Decisions use the resolved Tool instance, never the raw call name:
// capability declarations gate exec/network with fail-closed defaults for
// undeclared tools, CheckReadOnly classifies per-input writes, and path inputs
// are checked against DenyPaths and FSWorkspaceOnly WritableRoots. It never
// executes anything.
//
// Honest limitations:
//   - NetworkPolicy.AllowedHosts is not enforceable here; host-level egress
//     allow-listing requires a proxy or network namespace and is not provided
//     by the seatbelt/landlock light backends either.
//   - Shell path extraction for DenyPaths is heuristic (file commands and
//     write redirects); a shell can reference paths it cannot parse. Kernel
//     confinement via a sandbox.Sandbox backend is the real boundary.
//   - Under FSWorkspaceOnly, non-read-only calls by exec-capable or undeclared
//     tools are denied because the call layer cannot verify where a command
//     writes; use read-only commands or a backend for confined command writes.
//   - Path extraction treats Glob/Grep "pattern" inputs conservatively as
//     candidate paths, which can over-deny regexes resembling denied paths;
//     conversely a relative Glob pattern run against a broad base_dir can
//     still reach denied files (under-denial). The kernel backend is the
//     boundary for search tools.
//   - Configuring a policy does not route tool execution through
//     Sandbox.Execute; backend wiring is follow-up work.
func CheckSandboxPolicy(policy *sandbox.Policy, t Tool, input map[string]any) string {
	if policy == nil {
		return ""
	}
	if t == nil {
		if policyRestricts(policy) {
			return "sandbox policy: tool instance unavailable (fail-closed)"
		}
		return ""
	}
	caps, declared := toolCapabilities(t)

	// ---- Process policy: fail-closed for undeclared tools ----
	if !policy.Process.AllowExec && (!declared || caps.Exec) {
		return "sandbox policy denies command execution (AllowExec=false)"
	}

	// ---- Network policy: fail-closed for undeclared tools. NetUnspecified
	// (the zero value) requests no network restriction. ----
	if policy.Network.Mode == sandbox.NetDisabled && (!declared || caps.Network) {
		return "sandbox policy denies network access (NetDisabled)"
	}

	// ---- Filesystem policy: content-aware write detection ----
	mayWrite := !t.CheckReadOnly(input)
	if declared && !caps.Write {
		mayWrite = false
	}
	if mayWrite {
		switch policy.FileSystem.Mode {
		case sandbox.FSReadOnly:
			return "sandbox policy enforces read-only filesystem"
		case sandbox.FSWorkspaceOnly:
			if !declared || caps.Exec {
				return "sandbox policy: FSWorkspaceOnly cannot verify write targets for this tool; use read-only inputs or a sandbox backend"
			}
			if reason := checkWritableRoots(policy, input); reason != "" {
				return reason
			}
		}
	}

	// ---- DenyPaths apply to every path-bearing input, read or write ----
	if len(policy.FileSystem.DenyPaths) > 0 {
		for _, fp := range extractInputPaths(input) {
			if pathDenied(fp, policy.FileSystem.DenyPaths) {
				return fmt.Sprintf("path %q denied by sandbox policy", fp)
			}
		}
	}

	return ""
}

// policyRestricts reports whether any policy dimension is restrictive enough
// that an unresolvable tool must be denied.
func policyRestricts(policy *sandbox.Policy) bool {
	return !policy.Process.AllowExec ||
		policy.Network.Mode == sandbox.NetDisabled ||
		policy.FileSystem.Mode == sandbox.FSReadOnly ||
		policy.FileSystem.Mode == sandbox.FSWorkspaceOnly
}

// checkWritableRoots verifies that every extractable write target of a
// non-exec, write-declared tool lies within the policy's WritableRoots. No
// extractable target means the write cannot be verified and is denied.
func checkWritableRoots(policy *sandbox.Policy, input map[string]any) string {
	targets := writeTargetPaths(input)
	if len(targets) == 0 {
		return "sandbox policy: FSWorkspaceOnly requires a verifiable file target (file_path)"
	}
	roots := make([]string, 0, len(policy.FileSystem.WritableRoots))
	for _, r := range policy.FileSystem.WritableRoots {
		roots = append(roots, resolvePolicyPath(r))
	}
	for _, tp := range targets {
		resolved := resolvePolicyPath(tp)
		inside := false
		for _, r := range roots {
			if withinRoot(r, resolved) {
				inside = true
				break
			}
		}
		if !inside {
			return fmt.Sprintf("path %q is outside the sandbox WritableRoots", tp)
		}
	}
	return ""
}

// writeTargetPaths returns the file targets a write-capable tool call names.
func writeTargetPaths(input map[string]any) []string {
	var paths []string
	for _, key := range []string{"file_path", "filePath", "notebook_path", "path"} {
		if p, ok := input[key].(string); ok && p != "" {
			paths = append(paths, p)
		}
	}
	return paths
}

// extractInputPaths returns every path referenced by a tool call's input,
// independent of the tool's name: the path-bearing schema keys used by the
// built-ins, plus file paths parsed out of shell commands (best-effort).
func extractInputPaths(input map[string]any) []string {
	var paths []string
	for _, key := range []string{"file_path", "filePath", "notebook_path", "path", "base_dir", "pattern"} {
		if p, ok := input[key].(string); ok && p != "" {
			paths = append(paths, p)
		}
	}
	if cmd, ok := input["command"].(string); ok && strings.TrimSpace(cmd) != "" {
		paths = append(paths, ExtractFilePaths(cmd)...)
		if f, err := parseBashAST(cmd); err == nil {
			paths = append(paths, extractWriteRedirectTargets(f)...)
		}
	}
	return paths
}

// resolvePolicyPath absolutizes and resolves symlinks (leniently, so a target
// that does not exist yet still resolves its existing ancestors).
func resolvePolicyPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	return evalSymlinksLenient(abs)
}

// pathDenied reports whether fp falls under any deny path. Both sides are
// compared lexically (absolutized) AND symlink-resolved, so a symlinked deny
// entry, a symlinked input, or a relative input cannot bypass the list.
func pathDenied(fp string, denyPaths []string) bool {
	abs, err := filepath.Abs(fp)
	if err != nil {
		abs = filepath.Clean(fp)
	}
	resolved := evalSymlinksLenient(abs)
	for _, deny := range denyPaths {
		denyAbs, err := filepath.Abs(deny)
		if err != nil {
			denyAbs = filepath.Clean(deny)
		}
		denyResolved := evalSymlinksLenient(denyAbs)
		for _, d := range []string{denyAbs, denyResolved} {
			for _, c := range []string{abs, resolved} {
				if c == d || strings.HasPrefix(c, d+string(filepath.Separator)) {
					return true
				}
			}
		}
	}
	return false
}
