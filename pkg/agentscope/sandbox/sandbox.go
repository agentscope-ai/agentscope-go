package sandbox

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"
)

type policyCtxKey struct{}

// WithPolicy returns a copy of ctx carrying the given sandbox Policy.
func WithPolicy(ctx context.Context, p *Policy) context.Context {
	return context.WithValue(ctx, policyCtxKey{}, p)
}

// GetPolicy returns the sandbox Policy attached to ctx, or nil.
func GetPolicy(ctx context.Context) *Policy {
	if v, ok := ctx.Value(policyCtxKey{}).(*Policy); ok {
		return v
	}
	return nil
}

// Sandbox defines the interface for sandboxed command execution.
type Sandbox interface {
	Type() string
	Available() bool
	Execute(ctx context.Context, req *ExecRequest) (*ExecResult, error)
	Setup(ctx context.Context, policy Policy) error
	Teardown(ctx context.Context) error
}

// ExecRequest describes a command to execute in a sandbox.
type ExecRequest struct {
	Command string
	Args    []string
	Dir     string
	Env     map[string]string
	Timeout time.Duration
}

// ExecResult holds the outcome of a sandboxed command execution.
type ExecResult struct {
	ExitCode int
	Stdout   string
	Stderr   string
	Duration time.Duration
}

// FSMode controls filesystem access within a sandbox.
type FSMode int

const (
	// FSReadOnly restricts the sandbox to read-only filesystem access.
	FSReadOnly FSMode = iota
	// FSWorkspaceOnly allows writes only within the workspace root.
	FSWorkspaceOnly
	// FSFullAccess allows unrestricted filesystem access.
	FSFullAccess
)

// NetMode controls network access within a sandbox.
type NetMode int

const (
	// NetUnspecified is the zero value: no network restriction is requested.
	// Backends apply no network confinement and the call-level policy check
	// does not deny network-capable tools. It exists so a policy that never
	// sets Network.Mode does not accidentally demand network confinement a
	// kernel may not support.
	NetUnspecified NetMode = iota
	// NetDisabled blocks all network access from the sandbox. Backends that
	// cannot honor it (e.g. Landlock below ABI 4) fail closed at Setup.
	NetDisabled
	// NetAllowList permits network access only to explicitly allowed hosts/ports.
	// The light backends cannot filter by host: with only AllowedHosts (or no
	// AllowedPorts) they apply NO network confinement, so this mode is fail-open
	// there. Use NetDisabled or an egress proxy for real network control.
	NetAllowList
	// NetFullAccess allows unrestricted network access.
	NetFullAccess
)

// FileSystemPolicy configures filesystem restrictions for a sandbox.
type FileSystemPolicy struct {
	Mode          FSMode
	WritableRoots []string
	// DenyPaths denies a tool call when any path extracted from its input
	// (path-bearing schema keys, plus heuristic shell parsing) equals or
	// falls under a listed path; comparisons are absolutized and
	// symlink-resolved. This is best-effort, not a complete isolation
	// boundary: a Grep over a parent directory can still return a denied
	// file's content because search results are not path-checked, and a
	// shell can reference paths the extractor cannot parse. Kernel
	// confinement through a Sandbox backend (e.g. Seatbelt, which denies
	// these paths for read and write) is the real enforcement boundary for
	// search and exec tools.
	DenyPaths []string
}

// NetworkPolicy configures network restrictions for a sandbox.
type NetworkPolicy struct {
	Mode         NetMode
	AllowedHosts []string
	AllowedPorts []int
}

// ProcessPolicy configures process execution restrictions for a sandbox.
type ProcessPolicy struct {
	// AllowExec permits tools that may spawn OS processes. The zero value
	// (false) is fail-closed: the call-level policy check denies exec-capable
	// tools and tools that declare no capabilities.
	AllowExec bool
	// MaxProcesses is advisory only: neither light backend enforces it
	// (RLIMIT_NPROC is per-UID rather than per-sandbox; Seatbelt has no
	// equivalent limit).
	MaxProcesses int
}

// ResourcePolicy configures resource limits for a sandbox.
type ResourcePolicy struct {
	MaxMemoryMB   int
	MaxCPUPercent int
	MaxDiskMB     int
	TimeoutSec    int
}

// Policy aggregates all sandbox restriction policies.
type Policy struct {
	FileSystem FileSystemPolicy
	Network    NetworkPolicy
	Process    ProcessPolicy
	Resources  ResourcePolicy
}

// SandboxProvider creates Sandbox instances.
type SandboxProvider interface {
	Name() string
	Priority() int
	Available() bool
	Create(cfg map[string]any) (Sandbox, error)
}

var (
	registryMu sync.RWMutex
	providers  []SandboxProvider
)

// RegisterProvider adds a SandboxProvider to the global registry.
func RegisterProvider(p SandboxProvider) {
	registryMu.Lock()
	defer registryMu.Unlock()
	providers = append(providers, p)
}

// ListProviders returns a copy of all registered providers.
func ListProviders() []SandboxProvider {
	registryMu.RLock()
	defer registryMu.RUnlock()
	out := make([]SandboxProvider, len(providers))
	copy(out, providers)
	return out
}

// AutoSelect picks the highest-priority available provider, creates a sandbox,
// and sets it up with the given policy. Providers that report Available() ==
// false are skipped. A provider that is available but fails Create or Setup
// aborts selection with that error (fail-closed): silently falling through to
// a weaker provider such as noop would drop the requested confinement. This is
// stricter than AutoSelectStrict, which tries every explicitly named provider;
// AutoSelect's registry includes auto-registered fallbacks the caller never
// chose. After a failed Setup the instance is torn down with an independent
// five-second context before the error is returned.
func AutoSelect(policy Policy) (Sandbox, error) { //nolint:gocritic // public API
	registryMu.RLock()
	sorted := make([]SandboxProvider, len(providers))
	copy(sorted, providers)
	registryMu.RUnlock()

	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Priority() > sorted[j].Priority()
	})

	for _, p := range sorted {
		if !p.Available() {
			continue
		}
		sb, err := p.Create(nil)
		if err != nil {
			return nil, fmt.Errorf("sandbox: provider %q create: %w", p.Name(), err)
		}
		if strictNil(sb) {
			return nil, fmt.Errorf("sandbox: provider %q returned a nil sandbox", p.Name())
		}
		if err := sb.Setup(context.Background(), policy); err != nil {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			cleanupErr := sb.Teardown(cleanupCtx)
			cancel()
			if cleanupErr != nil {
				return nil, fmt.Errorf("sandbox: provider %q setup: %w (teardown: %v)", p.Name(), err, cleanupErr)
			}
			return nil, fmt.Errorf("sandbox: provider %q setup: %w", p.Name(), err)
		}
		return sb, nil
	}
	return nil, &NoAvailableSandboxError{}
}

// NoAvailableSandboxError is returned when no sandbox provider is available.
type NoAvailableSandboxError struct{}

func (e *NoAvailableSandboxError) Error() string {
	return "sandbox: no available provider"
}

// ResetProviders clears the global provider registry. Intended for test cleanup.
func ResetProviders() {
	registryMu.Lock()
	providers = nil
	registryMu.Unlock()
}
