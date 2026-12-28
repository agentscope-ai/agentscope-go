package credential

import (
	"context"
	"errors"
	"reflect"
	"runtime"
	"testing"
)

type keychainCall struct {
	name  string
	args  []string
	stdin []byte
}

type fakeKeychainRunner struct {
	calls []keychainCall
	out   []byte
	err   error
}

func (f *fakeKeychainRunner) run(_ context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, keychainCall{name: name, args: args, stdin: stdin})
	return f.out, f.err
}

func TestOSKeychainDarwinCommands(t *testing.T) {
	runner := &fakeKeychainRunner{out: []byte("secret-value\n")}
	keychain := &OSKeychain{goos: "darwin", run: runner.run}
	ctx := context.Background()

	if err := keychain.Set(ctx, "svc", "acct", []byte("secret-value")); err != nil {
		t.Fatalf("Set: %v", err)
	}
	got, err := keychain.Get(ctx, "svc", "acct")
	if err != nil || string(got) != "secret-value" {
		t.Fatalf("Get = %q, %v (trailing newline should be trimmed)", got, err)
	}
	if err := keychain.Delete(ctx, "svc", "acct"); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	want := []keychainCall{
		{name: "security", args: []string{"add-generic-password", "-U", "-s", "svc", "-a", "acct", "-w", "secret-value"}},
		{name: "security", args: []string{"find-generic-password", "-s", "svc", "-a", "acct", "-w"}},
		{name: "security", args: []string{"delete-generic-password", "-s", "svc", "-a", "acct"}},
	}
	if !reflect.DeepEqual(runner.calls, want) {
		t.Errorf("calls = %+v, want %+v", runner.calls, want)
	}
}

func TestOSKeychainLinuxCommands(t *testing.T) {
	runner := &fakeKeychainRunner{out: []byte("secret-value")}
	keychain := &OSKeychain{goos: "linux", run: runner.run}
	ctx := context.Background()

	if err := keychain.Set(ctx, "svc", "acct", []byte("secret-value")); err != nil {
		t.Fatalf("Set: %v", err)
	}
	got, err := keychain.Get(ctx, "svc", "acct")
	if err != nil || string(got) != "secret-value" {
		t.Fatalf("Get = %q, %v", got, err)
	}
	if err := keychain.Delete(ctx, "svc", "acct"); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	if runner.calls[0].name != "secret-tool" || string(runner.calls[0].stdin) != "secret-value" {
		t.Errorf("store should pass secret via stdin: %+v", runner.calls[0])
	}
	wantArgs := [][]string{
		{"store", "--label=svc", "service", "svc", "account", "acct"},
		{"lookup", "service", "svc", "account", "acct"},
		{"clear", "service", "svc", "account", "acct"},
	}
	for index, call := range runner.calls {
		if !reflect.DeepEqual(call.args, wantArgs[index]) {
			t.Errorf("call %d args = %v, want %v", index, call.args, wantArgs[index])
		}
	}

	empty := &fakeKeychainRunner{out: nil}
	emptyKeychain := &OSKeychain{goos: "linux", run: empty.run}
	if _, err := emptyKeychain.Get(ctx, "svc", "acct"); !errors.Is(err, ErrSecretNotFound) {
		t.Errorf("empty lookup = %v, want ErrSecretNotFound", err)
	}
}

func TestOSKeychainNotFoundMapping(t *testing.T) {
	runner := &fakeKeychainRunner{err: errors.New("exit status 44: The specified item could not be found in the keychain.")}
	keychain := &OSKeychain{goos: "darwin", run: runner.run}
	ctx := context.Background()
	if _, err := keychain.Get(ctx, "svc", "acct"); !errors.Is(err, ErrSecretNotFound) {
		t.Errorf("Get not found = %v", err)
	}
	if err := keychain.Delete(ctx, "svc", "acct"); !errors.Is(err, ErrSecretNotFound) {
		t.Errorf("Delete not found = %v", err)
	}
	runner.err = errors.New("exit status 1: permission denied")
	if _, err := keychain.Get(ctx, "svc", "acct"); err == nil || errors.Is(err, ErrSecretNotFound) {
		t.Errorf("other errors must not map to not-found: %v", err)
	}
}

func TestOSKeychainUnsupportedPlatform(t *testing.T) {
	keychain := &OSKeychain{goos: "windows", run: (&fakeKeychainRunner{}).run}
	ctx := context.Background()
	if err := keychain.Set(ctx, "s", "a", []byte("x")); !errors.Is(err, ErrKeychainUnsupported) {
		t.Errorf("Set = %v", err)
	}
	if _, err := keychain.Get(ctx, "s", "a"); !errors.Is(err, ErrKeychainUnsupported) {
		t.Errorf("Get = %v", err)
	}
	if err := keychain.Delete(ctx, "s", "a"); !errors.Is(err, ErrKeychainUnsupported) {
		t.Errorf("Delete = %v", err)
	}
}

func TestNewOSKeychainAndInterface(t *testing.T) {
	var _ SecureStore = (*OSKeychain)(nil)
	var _ SecureStore = (*FileStore)(nil)
	keychain := NewOSKeychain()
	if keychain == nil || keychain.goos != runtime.GOOS || keychain.run == nil {
		t.Fatalf("NewOSKeychain = %+v", keychain)
	}
}
