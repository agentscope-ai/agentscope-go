package sandbox

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

type strictTestProvider struct {
	name      string
	priority  int
	available bool
	create    func() (Sandbox, error)
}

func (p strictTestProvider) Name() string                           { return p.name }
func (p strictTestProvider) Priority() int                          { return p.priority }
func (p strictTestProvider) Available() bool                        { return p.available }
func (p strictTestProvider) Create(map[string]any) (Sandbox, error) { return p.create() }

type strictTestSandbox struct {
	NoopSandbox
	setup    func(context.Context) error
	teardown func(context.Context) error
}

func (s *strictTestSandbox) Setup(ctx context.Context, _ Policy) error { //nolint:gocritic // implements Sandbox
	return s.setup(ctx)
}
func (s *strictTestSandbox) Teardown(ctx context.Context) error { return s.teardown(ctx) }

func TestAutoSelectStrictFallbackAndNoImplicitNoop(t *testing.T) {
	ResetProviders()
	t.Cleanup(func() { ResetProviders(); RegisterProvider(noopProvider{}) })
	RegisterProvider(noopProvider{})
	first := strictTestProvider{name: "first", priority: 3, available: true, create: func() (Sandbox, error) { return nil, errors.New("secret-credential") }}
	sb := &strictTestSandbox{setup: func(context.Context) error { return nil }, teardown: func(context.Context) error { return nil }}
	second := strictTestProvider{name: "second", priority: 2, available: true, create: func() (Sandbox, error) { return sb, nil }}
	RegisterProvider(first)
	RegisterProvider(second)
	got, err := AutoSelectStrict(context.Background(), Policy{}, []string{"first", "second"})
	if err != nil || got != sb {
		t.Fatalf("fallback = %v, %v", got, err)
	}
	_, err = AutoSelectStrict(context.Background(), Policy{}, []string{"first"})
	if err == nil || strings.Contains(err.Error(), "secret-credential") {
		t.Fatalf("failure leaked or missing: %v", err)
	}
	_, err = AutoSelectStrict(context.Background(), Policy{}, nil)
	if err == nil {
		t.Fatal("empty allowlist unexpectedly selected a sandbox")
	}
}

func TestAutoSelectStrictCancellationStillCleansUp(t *testing.T) {
	ResetProviders()
	t.Cleanup(func() { ResetProviders(); RegisterProvider(noopProvider{}) })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cleaned, next := false, false
	sb := &strictTestSandbox{setup: func(context.Context) error { cancel(); return errors.New("secret") }, teardown: func(ctx context.Context) error {
		cleaned = true
		if ctx.Err() != nil {
			t.Error("cleanup context already canceled")
		}
		return nil
	}}
	RegisterProvider(strictTestProvider{name: "first", priority: 2, available: true, create: func() (Sandbox, error) { return sb, nil }})
	RegisterProvider(strictTestProvider{name: "second", priority: 1, available: true, create: func() (Sandbox, error) { next = true; return nil, nil }})
	_, err := autoSelectStrict(ctx, Policy{}, []string{"first", "second"}, 100*time.Millisecond)
	if err == nil || !cleaned || next {
		t.Fatalf("err=%v cleaned=%v next=%v", err, cleaned, next)
	}
}

func TestAutoSelectStrictValidatesBeforeCreating(t *testing.T) {
	ResetProviders()
	t.Cleanup(func() { ResetProviders(); RegisterProvider(noopProvider{}) })
	called := false
	p := strictTestProvider{name: "known", available: true, create: func() (Sandbox, error) { called = true; return NoopSandbox{}, nil }}
	RegisterProvider(p)
	for _, names := range [][]string{{"known", "missing-secret"}, {"known", "known"}, {""}} {
		_, err := AutoSelectStrict(context.Background(), Policy{}, names)
		if err == nil || called || strings.Contains(err.Error(), "missing-secret") {
			t.Fatalf("names=%v err=%v called=%v", names, err, called)
		}
	}
	RegisterProvider(p)
	if _, err := AutoSelectStrict(context.Background(), Policy{}, []string{"known"}); err == nil || called {
		t.Fatalf("ambiguous provider: %v", err)
	}
	if _, err := AutoSelectStrict(nil, Policy{}, []string{"known"}); err == nil { //nolint:staticcheck // explicitly exercises nil-context rejection
		t.Fatal("nil context accepted")
	}
}

func TestAutoSelectStrictCleanupFailureStopsFallback(t *testing.T) {
	ResetProviders()
	t.Cleanup(func() { ResetProviders(); RegisterProvider(noopProvider{}) })
	next := false
	sb := &strictTestSandbox{setup: func(context.Context) error { return errors.New("setup-secret") }, teardown: func(ctx context.Context) error { <-ctx.Done(); return errors.New("cleanup-secret") }}
	RegisterProvider(strictTestProvider{name: "first", priority: 2, available: true, create: func() (Sandbox, error) { return sb, nil }})
	RegisterProvider(strictTestProvider{name: "next", priority: 1, available: true, create: func() (Sandbox, error) { next = true; return NoopSandbox{}, nil }})
	_, err := autoSelectStrict(context.Background(), Policy{}, []string{"first", "next"}, time.Millisecond)
	if err == nil || next || strings.Contains(err.Error(), "secret") {
		t.Fatalf("err=%v next=%v", err, next)
	}
}

func TestAutoSelectStrictNilAndAmbiguousCreate(t *testing.T) {
	ResetProviders()
	t.Cleanup(func() { ResetProviders(); RegisterProvider(noopProvider{}) })
	var nilSandbox *strictTestSandbox
	RegisterProvider(strictTestProvider{name: "nil", priority: 2, available: true, create: func() (Sandbox, error) { return nilSandbox, nil }})
	RegisterProvider(strictTestProvider{name: "inconsistent", priority: 1, available: true, create: func() (Sandbox, error) { return NoopSandbox{}, errors.New("sensitive") }})
	_, err := AutoSelectStrict(context.Background(), Policy{}, []string{"nil", "inconsistent"})
	if err == nil || strings.Contains(err.Error(), "sensitive") || !strings.Contains(err.Error(), "position") && !strings.Contains(err.Error(), "provider 1") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestAutoSelectStrictSetupFallbackAndExplicitNoop(t *testing.T) {
	ResetProviders()
	t.Cleanup(func() { ResetProviders(); RegisterProvider(noopProvider{}) })
	cleaned := false
	failing := &strictTestSandbox{setup: func(context.Context) error { return errors.New("setup") }, teardown: func(context.Context) error { cleaned = true; return nil }}
	RegisterProvider(noopProvider{})
	RegisterProvider(strictTestProvider{name: "broken", priority: 10, available: true, create: func() (Sandbox, error) { return failing, nil }})
	got, err := AutoSelectStrict(context.Background(), Policy{}, []string{"noop", "broken"})
	if err != nil || got == nil || got.Type() != "noop" || !cleaned {
		t.Fatalf("got=%v err=%v cleaned=%v", got, err, cleaned)
	}
}

func TestAutoSelectStrictUnavailableAndCancellation(t *testing.T) {
	ResetProviders()
	t.Cleanup(func() { ResetProviders(); RegisterProvider(noopProvider{}) })
	called := false
	RegisterProvider(strictTestProvider{name: "offline", available: false, create: func() (Sandbox, error) { called = true; return nil, nil }})
	_, err := AutoSelectStrict(context.Background(), Policy{}, []string{"offline"})
	if err == nil || !strings.Contains(err.Error(), "unavailable") || called {
		t.Fatalf("err=%v called=%v", err, called)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = AutoSelectStrict(ctx, Policy{}, []string{"offline"})
	if !errors.Is(err, context.Canceled) || called {
		t.Fatalf("err=%v called=%v", err, called)
	}
}

func TestAutoSelectStrictPreservesPolicyAndInputOrderOnTies(t *testing.T) {
	ResetProviders()
	t.Cleanup(func() { ResetProviders(); RegisterProvider(noopProvider{}) })
	policy := Policy{FileSystem: FileSystemPolicy{Mode: FSWorkspaceOnly}, Network: NetworkPolicy{Mode: NetAllowList}}
	var received Policy
	second := &strictTestSandbox{setup: func(_ context.Context) error { t.Fatal("wrong equal-priority provider chosen"); return nil }, teardown: func(context.Context) error { return nil }}
	RegisterProvider(strictTestProvider{name: "second", priority: 1, available: true, create: func() (Sandbox, error) { return second, nil }})
	first := &strictTestSandbox{setup: func(context.Context) error { return nil }, teardown: func(context.Context) error { return nil }}
	RegisterProvider(&policyTestProvider{name: "first", target: first, received: &received})
	got, err := AutoSelectStrict(context.Background(), policy, []string{"first", "second"})
	if err != nil || got == nil || received.FileSystem.Mode != FSWorkspaceOnly || received.Network.Mode != NetAllowList {
		t.Fatalf("got=%v err=%v policy=%+v", got, err, received)
	}
}

type policyTestProvider struct {
	name     string
	target   *strictTestSandbox
	received *Policy
}

func (p *policyTestProvider) Name() string    { return p.name }
func (p *policyTestProvider) Priority() int   { return 1 }
func (p *policyTestProvider) Available() bool { return true }
func (p *policyTestProvider) Create(map[string]any) (Sandbox, error) {
	return &policyTestSandbox{strictTestSandbox: p.target, received: p.received}, nil
}

type policyTestSandbox struct {
	*strictTestSandbox
	received *Policy
}

func (s *policyTestSandbox) Setup(ctx context.Context, policy Policy) error { //nolint:gocritic // implements Sandbox
	*s.received = policy
	return s.strictTestSandbox.Setup(ctx, policy)
}

func TestAutoSelectStrictCreateCancellationCleansAndStops(t *testing.T) {
	ResetProviders()
	t.Cleanup(func() { ResetProviders(); RegisterProvider(noopProvider{}) })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cleaned, next := false, false
	sb := &strictTestSandbox{setup: func(context.Context) error { t.Fatal("setup after cancellation"); return nil }, teardown: func(ctx context.Context) error { cleaned = ctx.Err() == nil; return nil }}
	RegisterProvider(strictTestProvider{name: "first", priority: 2, available: true, create: func() (Sandbox, error) { cancel(); return sb, nil }})
	RegisterProvider(strictTestProvider{name: "next", priority: 1, available: true, create: func() (Sandbox, error) { next = true; return NoopSandbox{}, nil }})
	_, err := AutoSelectStrict(ctx, Policy{}, []string{"first", "next"})
	if !errors.Is(err, context.Canceled) || !cleaned || next {
		t.Fatalf("err=%v cleaned=%v next=%v", err, cleaned, next)
	}
}

func TestAutoSelectStrictTypedNilFallsBack(t *testing.T) {
	ResetProviders()
	t.Cleanup(func() { ResetProviders(); RegisterProvider(noopProvider{}) })
	var empty *strictTestSandbox
	RegisterProvider(strictTestProvider{name: "nil", priority: 1, available: true, create: func() (Sandbox, error) { return empty, nil }})
	RegisterProvider(noopProvider{})
	got, err := AutoSelectStrict(context.Background(), Policy{}, []string{"nil", "noop"})
	if err != nil || got.Type() != "noop" {
		t.Fatalf("got=%v err=%v", got, err)
	}
}

func TestAutoSelectStrictExpiredCleanupStopsEvenIfProviderReturnsNil(t *testing.T) {
	ResetProviders()
	t.Cleanup(func() { ResetProviders(); RegisterProvider(noopProvider{}) })
	next := false
	sb := &strictTestSandbox{setup: func(context.Context) error { return errors.New("fail") }, teardown: func(ctx context.Context) error { <-ctx.Done(); return nil }}
	RegisterProvider(strictTestProvider{name: "first", priority: 2, available: true, create: func() (Sandbox, error) { return sb, nil }})
	RegisterProvider(strictTestProvider{name: "next", priority: 1, available: true, create: func() (Sandbox, error) { next = true; return NoopSandbox{}, nil }})
	_, err := autoSelectStrict(context.Background(), Policy{}, []string{"first", "next"}, time.Millisecond)
	if err == nil || next {
		t.Fatalf("err=%v next=%v", err, next)
	}
}
