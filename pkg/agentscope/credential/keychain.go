package credential

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
)

// OSKeychain is a SecureStore backed by the platform keychain via its CLI:
//   - macOS: /usr/bin/security (add/find/delete-generic-password)
//   - Linux: secret-tool from libsecret (store/lookup/clear)
//
// Other platforms return ErrKeychainUnsupported. On macOS the secret is
// passed as a command argument and is briefly visible in process listings
// (the same tradeoff as go-keyring); prefer FileStore or a dedicated secret
// manager where that matters. Tests inject a fake command runner; no live OS
// keychain is required or exercised by the test suite.
type OSKeychain struct {
	goos string
	run  commandRunner
}

// ErrKeychainUnsupported is returned on platforms without a keychain adapter.
var ErrKeychainUnsupported = fmt.Errorf("credential: OS keychain unsupported on this platform")

type commandRunner func(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error)

// NewOSKeychain creates the platform keychain adapter.
func NewOSKeychain() *OSKeychain {
	return &OSKeychain{goos: runtime.GOOS, run: runKeychainCommand}
}

func runKeychainCommand(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	out, err := cmd.Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok && len(exitErr.Stderr) > 0 {
			return out, fmt.Errorf("%w: %s", err, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return out, err
	}
	return out, nil
}

// Set stores a secret in the OS keychain.
func (k *OSKeychain) Set(ctx context.Context, service, account string, secret []byte) error {
	switch k.goos {
	case "darwin":
		_, err := k.run(ctx, nil, "security", "add-generic-password",
			"-U", "-s", service, "-a", account, "-w", string(secret))
		return wrapKeychainError("store", err)
	case "linux":
		_, err := k.run(ctx, secret, "secret-tool", "store",
			"--label="+service, "service", service, "account", account)
		return wrapKeychainError("store", err)
	default:
		return ErrKeychainUnsupported
	}
}

// Get reads a secret from the OS keychain, returning ErrSecretNotFound when
// absent.
func (k *OSKeychain) Get(ctx context.Context, service, account string) ([]byte, error) {
	switch k.goos {
	case "darwin":
		out, err := k.run(ctx, nil, "security", "find-generic-password",
			"-s", service, "-a", account, "-w")
		if err != nil {
			if keychainNotFound(err) {
				return nil, ErrSecretNotFound
			}
			return nil, wrapKeychainError("read", err)
		}
		return bytes.TrimRight(out, "\r\n"), nil
	case "linux":
		out, err := k.run(ctx, nil, "secret-tool", "lookup",
			"service", service, "account", account)
		if err != nil {
			return nil, wrapKeychainError("read", err)
		}
		if len(out) == 0 {
			return nil, ErrSecretNotFound
		}
		return out, nil
	default:
		return nil, ErrKeychainUnsupported
	}
}

// Delete removes a secret from the OS keychain.
func (k *OSKeychain) Delete(ctx context.Context, service, account string) error {
	switch k.goos {
	case "darwin":
		_, err := k.run(ctx, nil, "security", "delete-generic-password",
			"-s", service, "-a", account)
		if keychainNotFound(err) {
			return ErrSecretNotFound
		}
		return wrapKeychainError("delete", err)
	case "linux":
		_, err := k.run(ctx, nil, "secret-tool", "clear",
			"service", service, "account", account)
		return wrapKeychainError("delete", err)
	default:
		return ErrKeychainUnsupported
	}
}

func keychainNotFound(err error) bool {
	return err != nil && strings.Contains(err.Error(), "could not be found")
}

func wrapKeychainError(op string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("credential: keychain %s: %w", op, err)
}
