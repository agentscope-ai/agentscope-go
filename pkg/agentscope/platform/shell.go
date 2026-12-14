package platform

// ShellType identifies the shell interpreter.
type ShellType int

const (
	ShellBash ShellType = iota
	ShellZsh
	ShellSh
	ShellPowerShell
	ShellCmd
)

var shellTypeNames = [...]string{
	"bash",
	"zsh",
	"sh",
	"powershell",
	"cmd",
}

func (s ShellType) String() string {
	if int(s) < len(shellTypeNames) {
		return shellTypeNames[s]
	}
	return "unknown"
}

// Shell holds the detected shell type and its executable path.
type Shell struct {
	Type ShellType
	Path string
}

// DeriveExecArgs returns the command-line arguments to execute a command
// string in this shell.
func (s Shell) DeriveExecArgs(command string) []string {
	switch s.Type {
	case ShellBash, ShellZsh, ShellSh:
		return []string{s.Path, "-c", command}
	case ShellPowerShell:
		// Under -Command, PowerShell already exits non-zero when a directly
		// written last statement fails, but it reports exit 1 for a failing
		// trailing native command instead of that command's own code, and a
		// stale $LASTEXITCODE can override a succeeding final statement. Append
		// a guard that preserves a failing native command's exit code and exits
		// non-zero on a failing last statement ($LASTEXITCODE when set, else 1)
		// without overriding success (upstream Python #4546, #239 item 13). A
		// newline separator keeps the guard a separate statement even when the
		// command ends in a comment.
		// Limitations: a scriptblock-wrapped failure (& { ... }) leaves $? true
		// after the invocation, so the guard does not catch it; and a failing
		// cmdlet after an earlier native command failure inherits the stale
		// native exit code (non-zero, but not necessarily 1).
		return []string{s.Path, "-NoProfile", "-Command",
			command + "\nif (-not $?) { if ($LASTEXITCODE) { exit $LASTEXITCODE } else { exit 1 } }"}
	case ShellCmd:
		return []string{s.Path, "/c", command}
	}
	return []string{s.Path, "-c", command}
}

// IsUnix returns true for bash, zsh, and sh shell types.
func (s Shell) IsUnix() bool {
	switch s.Type {
	case ShellBash, ShellZsh, ShellSh:
		return true
	}
	return false
}
