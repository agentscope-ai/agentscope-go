package permission

import "fmt"

// validMode reports whether mode is one of the engine's known policies.
func validMode(mode PermissionMode) bool {
	switch mode {
	case ModeDefault, ModeAcceptEdits, ModeExplore, ModeBypass, ModeDontAsk:
		return true
	}
	return false
}

// Mode returns the engine's current permission mode under the engine lock.
// Reading Context.Mode directly while another goroutine may call SetMode or
// CompareAndSwapMode is a data race; use this accessor instead.
func (e *Engine) Mode() PermissionMode {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.Context.Mode
}

// SetMode switches the engine's permission mode under the engine write lock
// and returns the previous mode. Checks that already hold the read lock keep
// evaluating the mode they started with; later checks observe the new one.
// An unknown mode is rejected and leaves the engine unchanged.
//
// The Context field stays exported for configuration before the engine is
// shared. Once goroutines may check permissions, mutate the mode only through
// SetMode or CompareAndSwapMode, and read it only through Mode or
// SnapshotContext: direct field access bypasses the lock.
func (e *Engine) SetMode(mode PermissionMode) (PermissionMode, error) {
	if !validMode(mode) {
		return "", fmt.Errorf("permission: unknown mode %q", mode)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	prev := e.Context.Mode
	e.Context.Mode = mode
	return prev, nil
}

// CompareAndSwapMode switches the mode to next only when the current mode
// equals expect, atomically under the engine write lock. It reports whether
// the swap happened. next must be a known mode; expect may be any value (a
// mismatch simply fails the swap). Callers use it to make a mode transition
// conditional on the state they inspected, so a concurrent host switch is
// detected instead of silently overwritten.
func (e *Engine) CompareAndSwapMode(expect, next PermissionMode) (bool, error) {
	if !validMode(next) {
		return false, fmt.Errorf("permission: unknown mode %q", next)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.Context.Mode != expect {
		return false, nil
	}
	e.Context.Mode = next
	return true, nil
}

// RemoveRulesBySource deletes every rule for toolName whose Source equals
// source from the allow, deny and ask maps, under the engine write lock, and
// reports how many rules were removed. It lets a subsystem that installed
// temporary rules (such as plan mode's exit gate) take them back without
// disturbing rules the host or the user configured under other sources.
func (e *Engine) RemoveRulesBySource(toolName, source string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	removed := 0
	for _, m := range []map[string][]Rule{e.Context.AllowRules, e.Context.DenyRules, e.Context.AskRules} {
		rules := m[toolName]
		kept := rules[:0]
		for _, rule := range rules {
			if rule.Source == source {
				removed++
				continue
			}
			kept = append(kept, rule)
		}
		if len(kept) == 0 {
			delete(m, toolName)
		} else {
			m[toolName] = kept
		}
	}
	return removed
}
