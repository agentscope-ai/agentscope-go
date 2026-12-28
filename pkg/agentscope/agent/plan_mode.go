package agent

import "github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/permission"

// WithPlanModeTools registers the enter_plan_mode and exit_plan_mode tools
// (codex plan-mode parity) on top of the permission engine: the model can
// enter a read-only planning phase (engine ModeExplore, modifications
// denied) and leave it only through the user's approval of the exit request.
// The controller installs an ask rule for exit_plan_mode while plan mode is
// active, so every engine mode routes the exit through confirmation; see
// permission.PlanMode for the transition and gate semantics.
//
// It requires WithPermissionContext: without a permission engine there is
// nothing to switch or gate, and the tools are not registered. Like
// WithPlanTool, registration happens after all options ran, so a WithToolkit
// replacement does not drop the tools. Entering is accepted only from
// ModeDefault and ModeAcceptEdits.
func WithPlanModeTools() AgentOption {
	return func(a *UnifiedAgent) { a.planModeEnabled = true }
}

// PlanMode returns the plan-mode controller when WithPlanModeTools ran with
// a permission context, else nil. Hosts use it to inspect the phase
// (Active), see what an approved exit would restore (RestoreTarget), or end
// the phase directly (Exit) as an explicit host decision.
func (a *UnifiedAgent) PlanMode() *permission.PlanMode {
	return a.planMode
}
