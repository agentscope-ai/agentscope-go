package sandbox

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"
)

// AutoSelectStrict tries only the named, registered providers in descending
// priority order. Empty, unknown, repeated, or ambiguously registered names are
// errors. The noop provider is used only when explicitly named. Diagnostics
// identify input positions and failure stages, never provider error messages.
//
// Setup receives ctx. Available and Create do not accept a context and cannot be
// interrupted. A failed Setup is followed by Teardown with an independent
// five-second context; a provider that ignores context may still block. Cleanup
// failure stops selection. Providers must support Teardown after a failed Setup
// or when cancellation occurs after Create but before Setup starts.
// A non-nil Sandbox returned together with a Create error is not transferred to
// the caller; selection stops because its ownership is ambiguous.
func AutoSelectStrict(ctx context.Context, policy Policy, names []string) (Sandbox, error) { //nolint:gocritic // matches AutoSelect and Sandbox.Setup
	return autoSelectStrict(ctx, policy, names, 5*time.Second)
}

func strictNil(value any) bool {
	if value == nil {
		return true
	}
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}

func autoSelectStrict(ctx context.Context, policy Policy, names []string, cleanupTimeout time.Duration) (Sandbox, error) { //nolint:gocritic // preserves the public policy value
	if ctx == nil {
		return nil, errors.New("sandbox: nil context")
	}
	if len(names) == 0 {
		return nil, errors.New("sandbox: empty provider selection")
	}
	type candidate struct {
		provider SandboxProvider
		index    int
	}
	registered := ListProviders()
	selected := make([]candidate, 0, len(names))
	seen := make(map[string]bool, len(names))
	for i, name := range names {
		if name == "" || seen[name] {
			return nil, fmt.Errorf("sandbox: invalid or repeated provider at position %d", i)
		}
		seen[name] = true
		var found SandboxProvider
		for _, p := range registered {
			if strictNil(p) {
				continue
			}
			if p.Name() == name {
				if found != nil {
					return nil, fmt.Errorf("sandbox: ambiguous provider at position %d", i)
				}
				found = p
			}
		}
		if found == nil {
			return nil, fmt.Errorf("sandbox: unknown provider at position %d", i)
		}
		selected = append(selected, candidate{found, i})
	}
	sort.SliceStable(selected, func(i, j int) bool { return selected[i].provider.Priority() > selected[j].provider.Priority() })
	var attempts []string
	for _, c := range selected {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !c.provider.Available() {
			attempts = append(attempts, fmt.Sprintf("%d: unavailable", c.index))
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sb, err := c.provider.Create(nil)
		if err != nil {
			if !strictNil(sb) {
				return nil, fmt.Errorf("sandbox: provider %d returned an instance with a create error", c.index)
			}
			attempts = append(attempts, fmt.Sprintf("%d: create failed", c.index))
			continue
		}
		if strictNil(sb) {
			attempts = append(attempts, fmt.Sprintf("%d: create returned nil", c.index))
			continue
		}
		setupErr := ctx.Err()
		if setupErr == nil {
			setupErr = sb.Setup(ctx, policy)
		}
		if setupErr == nil && ctx.Err() == nil {
			return sb, nil
		}
		cleanupCtx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
		cleanupErr := sb.Teardown(cleanupCtx)
		cleanupTimedOut := cleanupCtx.Err() != nil
		cancel()
		if cleanupErr != nil || cleanupTimedOut {
			return nil, fmt.Errorf("sandbox: provider %d cleanup failed", c.index)
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		attempts = append(attempts, fmt.Sprintf("%d: setup failed", c.index))
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("sandbox: no selected provider initialized (%s)", strings.Join(attempts, "; "))
}
