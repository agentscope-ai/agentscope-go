//go:build linux

package main

import (
	"fmt"
	"runtime"
	"syscall"
	"unsafe"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/sandbox"
	"golang.org/x/sys/unix"
)

// landlockRuleNetPort is LANDLOCK_RULE_NET_PORT, which x/sys does not export.
const landlockRuleNetPort = 2

// writeRightsV1 is the set of filesystem write rights present since ABI v1.
// Reads and execution are deliberately not handled, so confined commands can
// still read files and exec binaries.
const writeRightsV1 = unix.LANDLOCK_ACCESS_FS_WRITE_FILE |
	unix.LANDLOCK_ACCESS_FS_REMOVE_DIR |
	unix.LANDLOCK_ACCESS_FS_REMOVE_FILE |
	unix.LANDLOCK_ACCESS_FS_MAKE_CHAR |
	unix.LANDLOCK_ACCESS_FS_MAKE_DIR |
	unix.LANDLOCK_ACCESS_FS_MAKE_REG |
	unix.LANDLOCK_ACCESS_FS_MAKE_SOCK |
	unix.LANDLOCK_ACCESS_FS_MAKE_FIFO |
	unix.LANDLOCK_ACCESS_FS_MAKE_BLOCK |
	unix.LANDLOCK_ACCESS_FS_MAKE_SYM

func applyAndExec(cfg *sandbox.LandlockConfig) error {
	// Keep landlock_restrict_self and execve on the same OS thread.
	runtime.LockOSThread()

	// no_new_privs is required to restrict_self without CAP_SYS_ADMIN.
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("set no_new_privs: %w", err)
	}
	if err := applyLandlock(cfg); err != nil {
		return err
	}
	if err := applyRlimits(cfg); err != nil {
		return err
	}
	argv := append([]string{cfg.Command}, cfg.Args...)
	env := cfg.Env
	if env == nil {
		env = []string{}
	}
	return syscall.Exec(cfg.Command, argv, env)
}

// essentialDevicePaths are device sinks that stay writable under filesystem
// confinement so ordinary redirections (ls / > /dev/null) keep working, matching
// the seatbelt backend. They are real device nodes: writes discard data or
// reach the terminal, never the filesystem. /dev/stdout, /dev/stderr and
// /dev/fd/* are deliberately excluded because they can alias regular files the
// policy must protect.
var essentialDevicePaths = []string{"/dev/null", "/dev/zero", "/dev/full", "/dev/tty"}

// deviceWriteRights is the minimal right set granted on the essential devices:
// writing, plus truncate where the kernel handles it (shell `>` opens with
// O_TRUNC). Creation rights are never granted on devices.
func deviceWriteRights(abi int) uint64 {
	rights := uint64(unix.LANDLOCK_ACCESS_FS_WRITE_FILE)
	if abi >= 3 {
		rights |= unix.LANDLOCK_ACCESS_FS_TRUNCATE
	}
	return rights
}

// landlockPlan computes the handled access rights for cfg at the given ABI.
// It fails closed when TCP confinement is requested below ABI 4: silently
// dropping the network handling would run the command with network access the
// caller explicitly denied.
func landlockPlan(cfg *sandbox.LandlockConfig, abi int) (handledFS, handledNet uint64, err error) {
	netActive := cfg.BlockTCP || len(cfg.AllowedTCPPorts) > 0
	if netActive && abi < 4 {
		return 0, 0, fmt.Errorf("TCP confinement requires landlock ABI >= 4 (kernel has ABI %d)", abi)
	}
	if !cfg.FullAccess {
		handledFS = writeRightsV1
		if abi >= 2 {
			handledFS |= unix.LANDLOCK_ACCESS_FS_REFER
		}
		if abi >= 3 {
			handledFS |= unix.LANDLOCK_ACCESS_FS_TRUNCATE
		}
	}
	if netActive {
		handledNet = unix.LANDLOCK_ACCESS_NET_BIND_TCP | unix.LANDLOCK_ACCESS_NET_CONNECT_TCP
	}
	return handledFS, handledNet, nil
}

func applyLandlock(cfg *sandbox.LandlockConfig) error {
	netActive := cfg.BlockTCP || len(cfg.AllowedTCPPorts) > 0
	if cfg.FullAccess && !netActive {
		return nil
	}
	abi, ok := sandbox.LandlockABI()
	if !ok {
		return fmt.Errorf("landlock is not supported by this kernel")
	}
	handledFS, handledNet, err := landlockPlan(cfg, abi)
	if err != nil {
		return err
	}
	if handledFS == 0 && handledNet == 0 {
		return nil
	}

	rulesetFD, err := createRuleset(handledFS, handledNet)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(rulesetFD) }()

	if handledFS != 0 {
		if !cfg.ReadOnly {
			for _, root := range cfg.WritableRoots {
				if err := addPathRule(rulesetFD, root, handledFS); err != nil {
					return err
				}
			}
		}
		// Essential device sinks stay writable in both read-only and
		// workspace-only modes.
		for _, dev := range essentialDevicePaths {
			if err := addDeviceRule(rulesetFD, dev, deviceWriteRights(abi)); err != nil {
				return err
			}
		}
	}
	if handledNet != 0 && !cfg.BlockTCP {
		for _, port := range cfg.AllowedTCPPorts {
			if err := addNetRule(rulesetFD, uint64(port), handledNet); err != nil {
				return err
			}
		}
	}

	if _, _, errno := syscall.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, uintptr(rulesetFD), 0, 0); errno != 0 {
		return fmt.Errorf("landlock_restrict_self: %w", errno)
	}
	return nil
}

// addDeviceRule grants access on a single device node. Missing or inaccessible
// devices are skipped (skipping an allow is fail-closed), and a path that is
// not a character device never receives a grant, so a regular file planted at
// a device path cannot punch a hole in the confinement.
func addDeviceRule(rulesetFD int, path string, access uint64) error {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil //nolint:nilerr // optional device: absent/inaccessible means no grant
	}
	defer func() { _ = unix.Close(fd) }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil //nolint:nilerr // cannot verify the node: no grant
	}
	if st.Mode&unix.S_IFMT != unix.S_IFCHR {
		return nil
	}
	attr := struct {
		allowedAccess uint64
		parentFD      int32
	}{access, int32(fd)}
	if _, _, errno := syscall.Syscall6(unix.SYS_LANDLOCK_ADD_RULE,
		uintptr(rulesetFD), uintptr(unix.LANDLOCK_RULE_PATH_BENEATH), uintptr(unsafe.Pointer(&attr)), 0, 0, 0); errno != 0 {
		return fmt.Errorf("landlock_add_rule(device %q): %w", path, errno)
	}
	return nil
}

// createRuleset sizes the attribute to exactly the rights being handled, so an
// older kernel is not asked to parse fields it does not know.
func createRuleset(handledFS, handledNet uint64) (int, error) {
	if handledNet != 0 {
		attr := struct {
			fs  uint64
			net uint64
		}{handledFS, handledNet}
		fd, _, errno := syscall.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET,
			uintptr(unsafe.Pointer(&attr)), unsafe.Sizeof(attr), 0)
		if errno != 0 {
			return -1, fmt.Errorf("landlock_create_ruleset: %w", errno)
		}
		return int(fd), nil
	}
	attr := struct{ fs uint64 }{handledFS}
	fd, _, errno := syscall.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET,
		uintptr(unsafe.Pointer(&attr)), unsafe.Sizeof(attr), 0)
	if errno != 0 {
		return -1, fmt.Errorf("landlock_create_ruleset: %w", errno)
	}
	return int(fd), nil
}

func addPathRule(rulesetFD int, path string, access uint64) error {
	parentFD, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open writable root %q: %w", path, err)
	}
	defer func() { _ = unix.Close(parentFD) }()
	attr := struct {
		allowedAccess uint64
		parentFD      int32
	}{access, int32(parentFD)}
	if _, _, errno := syscall.Syscall6(unix.SYS_LANDLOCK_ADD_RULE,
		uintptr(rulesetFD), uintptr(unix.LANDLOCK_RULE_PATH_BENEATH), uintptr(unsafe.Pointer(&attr)), 0, 0, 0); errno != 0 {
		return fmt.Errorf("landlock_add_rule(path %q): %w", path, errno)
	}
	return nil
}

func addNetRule(rulesetFD int, port, access uint64) error {
	attr := struct {
		allowedAccess uint64
		port          uint64
	}{access, port}
	if _, _, errno := syscall.Syscall6(unix.SYS_LANDLOCK_ADD_RULE,
		uintptr(rulesetFD), uintptr(landlockRuleNetPort), uintptr(unsafe.Pointer(&attr)), 0, 0, 0); errno != 0 {
		return fmt.Errorf("landlock_add_rule(tcp port %d): %w", port, errno)
	}
	return nil
}

func applyRlimits(cfg *sandbox.LandlockConfig) error {
	if cfg.MaxMemoryMB > 0 {
		limitBytes := uint64(cfg.MaxMemoryMB) * 1024 * 1024
		if err := unix.Setrlimit(unix.RLIMIT_AS, &unix.Rlimit{Cur: limitBytes, Max: limitBytes}); err != nil {
			return fmt.Errorf("set RLIMIT_AS: %w", err)
		}
	}
	if cfg.MaxDiskMB > 0 {
		limitBytes := uint64(cfg.MaxDiskMB) * 1024 * 1024
		if err := unix.Setrlimit(unix.RLIMIT_FSIZE, &unix.Rlimit{Cur: limitBytes, Max: limitBytes}); err != nil {
			return fmt.Errorf("set RLIMIT_FSIZE: %w", err)
		}
	}
	return nil
}
