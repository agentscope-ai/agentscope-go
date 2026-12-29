package permission

import (
	"errors"
	"fmt"
	"sync"
)

// Plan-mode tool names. The tool package registers tools under these names;
// the controller installs the exit approval rule against ExitPlanModeToolName.
const (
	EnterPlanModeToolName = "enter_plan_mode"
	ExitPlanModeToolName  = "exit_plan_mode"
)

// planModeRuleSource tags the temporary ask rule plan mode installs so
// RemoveRulesBySource can take it back without touching host rules.
const planModeRuleSource = "plan_mode"

// ErrPlanModeActive reports an enter request while plan mode is already on.
var ErrPlanModeActive = errors.New("permission: plan mode is already active")

// ErrPlanModeInactive reports an exit request while plan mode is not on.
var ErrPlanModeInactive = errors.New("permission: plan mode is not active")

// PlanMode is a concurrency-safe controller for a read-only planning phase on
// top of an Engine. Enter switches the engine to ModeExplore, where the
// engine's existing explore policy denies every non-read-only invocation;
// Exit restores the mode Enter recorded. Transitions are atomic: the
// controller serializes Enter/Exit with its own mutex and uses the engine's
// CompareAndSwapMode so a concurrent host mode switch aborts the transition
// instead of being silently overwritten.
//
// The exit approval gate is an ask rule for exit_plan_mode installed on
// Enter. Every engine mode evaluates ask rules before its own fallback, so
// the gate holds everywhere: explore asks before the read-only check (the
// exit tool is not read-only, so without the rule it would be denied, never
// silently allowed), bypass still honors explicit ask rules, and dont_ask
// converts the ask to deny. Allow rules cannot shortcut it: explore never
// consults allow rules, and the exit tool emits no "always allow"
// suggestions. The rule is removed when plan mode ends.
//
// Enter is accepted only from ModeDefault and ModeAcceptEdits. ModeExplore
// already enforces read-only; ModeBypass and ModeDontAsk hosts are unattended
// or sandboxed, and exiting would need a user who may not exist. A host can
// still force any mode with Engine.SetMode; the controller detects that
// override on Exit and aborts rather than restoring over the host's choice.
//
// A PlanMode is bound to one Engine and must not be shared across engines.
// The zero value is not usable; construct it with NewPlanMode.
type PlanMode struct {
	mu      sync.Mutex
	engine  *Engine
	active  bool
	restore PermissionMode
}

// NewPlanMode binds a controller to engine. A nil engine or an engine without
// a Context is a configuration error.
func NewPlanMode(engine *Engine) (*PlanMode, error) {
	if engine == nil || engine.Context == nil {
		return nil, fmt.Errorf("permission: plan mode requires an engine with a context")
	}
	return &PlanMode{engine: engine}, nil
}

// Enter activates plan mode: it records the current mode and switches the
// engine to ModeExplore, then installs the exit approval rule. It fails when
// plan mode is already active or the current mode is not ModeDefault or
// ModeAcceptEdits. On failure the engine is left unchanged.
func (p *PlanMode) Enter() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.active {
		return ErrPlanModeActive
	}
	current := p.engine.Mode()
	switch current {
	case ModeDefault, ModeAcceptEdits:
	default:
		return fmt.Errorf("permission: plan mode cannot start from %q (want %q or %q)", current, ModeDefault, ModeAcceptEdits)
	}
	swapped, err := p.engine.CompareAndSwapMode(current, ModeExplore)
	if err != nil {
		return err
	}
	if !swapped {
		return fmt.Errorf("permission: mode changed concurrently while entering plan mode")
	}
	// Installed after the switch: in the window before the rule exists the
	// exit tool is not read-only, so explore denies it (fail closed).
	p.engine.AddRule(Rule{
		ToolName: ExitPlanModeToolName,
		Behavior: BehaviorAsk,
		Source:   planModeRuleSource,
	})
	p.restore = current
	p.active = true
	return nil
}

// Exit ends plan mode and restores the mode Enter recorded, returning it.
// The tool layer calls it only after the user approved the exit ask rule;
// calling it directly is the host's explicit decision. It fails when plan
// mode is not active, or when the engine no longer is in ModeExplore because
// the host switched modes: the controller then drops its rule and state
// without touching the host's mode.
func (p *PlanMode) Exit() (PermissionMode, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.active {
		return "", ErrPlanModeInactive
	}
	swapped, err := p.engine.CompareAndSwapMode(ModeExplore, p.restore)
	if err != nil {
		return "", err
	}
	if !swapped {
		p.engine.RemoveRulesBySource(ExitPlanModeToolName, planModeRuleSource)
		p.active = false
		p.restore = ""
		return "", fmt.Errorf("permission: host switched the mode during plan mode; exit aborted without restoring")
	}
	p.engine.RemoveRulesBySource(ExitPlanModeToolName, planModeRuleSource)
	restored := p.restore
	p.active = false
	p.restore = ""
	return restored, nil
}

// Active reports whether plan mode is currently on.
func (p *PlanMode) Active() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.active
}

// RestoreTarget returns the mode Exit will restore and whether plan mode is
// active. Tools use it to tell the user what approving the exit grants.
func (p *PlanMode) RestoreTarget() (PermissionMode, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.restore, p.active
}
