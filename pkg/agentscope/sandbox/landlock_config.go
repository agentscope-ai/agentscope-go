package sandbox

// LandlockConfig is the wire format passed from LandlockSandbox to the
// agentscope-landlock-exec helper. The helper applies the restrictions to
// itself and then execs Command, so the confinement travels with the child
// process rather than the calling agent.
//
// It lives in the sandbox package (not the helper) so both sides share one
// definition. Only the Linux helper acts on it; on other platforms the helper
// exits with an error.
type LandlockConfig struct {
	// Command is the absolute path of the binary to exec (resolved by the
	// parent, since execve does not search PATH).
	Command string `json:"command"`
	// Args are the command arguments (argv[1:]).
	Args []string `json:"args"`
	// Env is the full environment for the confined command ("key=value").
	Env []string `json:"env"`

	// ReadOnly denies every handled filesystem write right (no writable root
	// rules). Reads and execution stay unrestricted so commands still run.
	ReadOnly bool `json:"read_only"`
	// WritableRoots are canonical directories granted the handled write rights.
	// Ignored when ReadOnly or FullAccess is true.
	WritableRoots []string `json:"writable_roots"`
	// FullAccess skips filesystem confinement entirely.
	FullAccess bool `json:"full_access"`

	// BlockTCP handles the TCP bind/connect rights and adds no allow rules,
	// denying all TCP. Requires landlock ABI >= 4; below that the helper
	// refuses to run (fail-closed) rather than silently leaving TCP open.
	BlockTCP bool `json:"block_tcp"`
	// AllowedTCPPorts grants bind/connect on these ports (ABI >= 4). Ignored
	// when BlockTCP is true. Hostname allow-listing is NOT expressible here.
	AllowedTCPPorts []int `json:"allowed_tcp_ports"`

	// Resource limits applied with setrlimit before exec. Zero disables each.
	// MaxMemoryMB maps to RLIMIT_AS and MaxDiskMB to RLIMIT_FSIZE (per file).
	// ProcessPolicy.MaxProcesses and ResourcePolicy.MaxCPUPercent are not
	// applied in this version (RLIMIT_NPROC is per-UID, not per-sandbox).
	MaxMemoryMB int `json:"max_memory_mb"`
	MaxDiskMB   int `json:"max_disk_mb"`
}

// LandlockConfigEnv is the environment variable carrying the JSON config to the
// helper. Its presence also marks the process as a confined child.
const LandlockConfigEnv = "AGENTSCOPE_LANDLOCK_CONFIG"

// LandlockHelperName is the default helper binary name searched on PATH.
const LandlockHelperName = "agentscope-landlock-exec"
