package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/permission"
)

// PlanModeController is the permission-side contract the plan-mode tools
// drive. permission.PlanMode implements it; hosts may substitute their own
// implementation with the same approval semantics.
type PlanModeController interface {
	// Enter activates the read-only planning phase.
	Enter() error
	// Exit restores the pre-plan mode and returns it. The tool layer calls
	// it only after the exit request passed user approval.
	Exit() (permission.PermissionMode, error)
	// Active reports whether the planning phase is on.
	Active() bool
	// RestoreTarget returns the mode Exit will restore, and whether plan
	// mode is active.
	RestoreTarget() (permission.PermissionMode, bool)
}

var enterPlanModeSchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"reason": {
			"type": "string",
			"description": "Optional short reason for entering plan mode."
		}
	},
	"additionalProperties": false
}`)

var exitPlanModeSchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"plan_summary": {
			"type": "string",
			"description": "The plan you drafted, presented to the user for approval. Exiting plan mode restores write permissions only if the user approves this request."
		}
	},
	"required": ["plan_summary"],
	"additionalProperties": false
}`)

type enterPlanModeTool struct {
	BaseTool
	controller PlanModeController
}

// NewEnterPlanModeTool creates the enter_plan_mode tool: the model asks to
// start a read-only planning phase. The controller switches the permission
// engine to explore mode, where modifications are denied. Entering only
// narrows permissions, so the tool is read-only for permission purposes;
// exiting is gated separately (NewExitPlanModeTool). Panics on a nil
// controller: programmer error, mirroring NewUpdatePlanTool.
//
// Like update_plan, the tool is NOT concurrency-safe: mode transitions are
// ordered state changes.
func NewEnterPlanModeTool(controller PlanModeController) Tool {
	if controller == nil {
		panic("tool: NewEnterPlanModeTool requires a non-nil controller")
	}
	return &enterPlanModeTool{
		BaseTool: BaseTool{
			ToolName:        permission.EnterPlanModeToolName,
			ToolDescription: "Enter plan mode: a read-only planning phase. Modifications are denied while it is active; explore the codebase and draft a plan with update_plan, then call exit_plan_mode to request the user's approval to leave.",
			ToolSchema:      enterPlanModeSchema,
			ReadOnly:        true,
		},
		controller: controller,
	}
}

func (t *enterPlanModeTool) Execute(ctx context.Context, args map[string]any) (*ToolResponse, error) {
	if err := t.controller.Enter(); err != nil {
		return NewErrorResponse(err), nil
	}
	return NewTextResponse("Plan mode is active (explore mode, read-only): modifications are denied. Draft the plan with update_plan, then call exit_plan_mode to request approval to leave."), nil
}

// GenerateSuggestions returns none: entering plan mode is a per-decision
// transition, not something to learn an "always allow" rule for.
func (t *enterPlanModeTool) GenerateSuggestions(map[string]any) []permission.Rule { return nil }

type exitPlanModeTool struct {
	BaseTool
	controller PlanModeController
}

// NewExitPlanModeTool creates the exit_plan_mode tool: the model presents its
// plan and asks to leave the read-only planning phase. Leaving widens
// permissions, so it is never read-only and never auto-allowed: the
// controller's ask rule makes every engine mode route the call through user
// confirmation (dont_ask converts it to deny), and the tool additionally
// emits a bypass-immune Ask itself so a host that left explore mode still
// cannot skip the gate. Execute restores the previous mode only after the
// agent's confirmation flow approved the call. Panics on a nil controller.
//
// The tool is NOT concurrency-safe: mode transitions are ordered state
// changes.
func NewExitPlanModeTool(controller PlanModeController) Tool {
	if controller == nil {
		panic("tool: NewExitPlanModeTool requires a non-nil controller")
	}
	return &exitPlanModeTool{
		BaseTool: BaseTool{
			ToolName:        permission.ExitPlanModeToolName,
			ToolDescription: "Exit plan mode and restore write permissions. Requires the user's approval: present the plan you drafted in plan_summary. The call is denied while plan mode is not active.",
			ToolSchema:      exitPlanModeSchema,
		},
		controller: controller,
	}
}

// CheckPermissions denies the call when plan mode is off and otherwise
// requires confirmation that cannot be overridden by allow rules. In explore
// mode the controller's ask rule fires first; this check protects the other
// modes if the host switched the engine manually.
func (t *exitPlanModeTool) CheckPermissions(map[string]any, *permission.Context) permission.Decision {
	target, active := t.controller.RestoreTarget()
	if !active {
		return permission.Decision{
			Behavior:       permission.BehaviorDeny,
			Message:        "plan mode is not active; there is nothing to exit",
			DecisionReason: "exit_plan_mode is only valid during plan mode",
		}
	}
	return permission.Decision{
		Behavior:       permission.BehaviorAsk,
		BypassImmune:   true,
		Message:        fmt.Sprintf("Approve leaving plan mode? Write permissions will be restored to %q.", target),
		DecisionReason: fmt.Sprintf("Exiting plan mode restores permission mode %q", target),
	}
}

func (t *exitPlanModeTool) Execute(ctx context.Context, args map[string]any) (*ToolResponse, error) {
	summary, _ := args["plan_summary"].(string)
	if strings.TrimSpace(summary) == "" {
		return NewErrorResponse(fmt.Errorf("plan_summary is required: present the plan for approval")), nil
	}
	restored, err := t.controller.Exit()
	if err != nil {
		return NewErrorResponse(err), nil
	}
	return NewTextResponse(fmt.Sprintf("Plan mode ended. Permission mode restored to %q.", restored)), nil
}

// GenerateSuggestions returns none: an "always allow exit" rule would defeat
// the approval gate.
func (t *exitPlanModeTool) GenerateSuggestions(map[string]any) []permission.Rule { return nil }
