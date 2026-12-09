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
		// PowerShell exits 0 even when the last statement fails (non-terminating
		// error or a native command's $LASTEXITCODE). Propagate that failure so
		// callers report an error (upstream Python #4546, #239 item 13). A
		// newline separator keeps the guard a separate statement even when the
		// command ends in a comment.
		return []string{s.Path, "-NoProfile", "-Command",
			command + "\nif (-not $?) { exit 1 } elseif ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }"}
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
