package tool

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/permission"
)

type fakePlanController struct {
	active   bool
	restore  permission.PermissionMode
	enterErr error
	exitErr  error
	enters   int
	exits    int
}

func (f *fakePlanController) Enter() error {
	f.enters++
	if f.enterErr != nil {
		return f.enterErr
	}
	f.active = true
	return nil
}

func (f *fakePlanController) Exit() (permission.PermissionMode, error) {
	f.exits++
	if f.exitErr != nil {
		return "", f.exitErr
	}
	f.active = false
	return f.restore, nil
}

func (f *fakePlanController) Active() bool { return f.active }

func (f *fakePlanController) RestoreTarget() (permission.PermissionMode, bool) {
	return f.restore, f.active
}

func TestPlanModeToolMetadata(t *testing.T) {
	c := &fakePlanController{}
	enter := NewEnterPlanModeTool(c)
	exit := NewExitPlanModeTool(c)
	if enter.Name() != permission.EnterPlanModeToolName || exit.Name() != permission.ExitPlanModeToolName {
		t.Fatalf("names = %q / %q", enter.Name(), exit.Name())
	}
	if !enter.IsReadOnly() {
		t.Fatal("enter should be read-only (it only narrows permissions)")
	}
	if exit.IsReadOnly() {
		t.Fatal("exit must not be read-only (it widens permissions)")
	}
	if enter.IsConcurrencySafe() || exit.IsConcurrencySafe() {
		t.Fatal("mode transitions must not be concurrency-safe")
	}
	if len(enter.GenerateSuggestions(nil)) != 0 || len(exit.GenerateSuggestions(nil)) != 0 {
		t.Fatal("plan-mode tools must not suggest always-allow rules")
	}
	for _, schema := range []json.RawMessage{enter.InputSchema(), exit.InputSchema()} {
		var parsed map[string]any
		if err := json.Unmarshal(schema, &parsed); err != nil {
			t.Fatalf("invalid schema: %v", err)
		}
	}
}

func TestEnterPlanModeToolExecute(t *testing.T) {
	c := &fakePlanController{}
	tool := NewEnterPlanModeTool(c)
	resp, err := tool.Execute(context.Background(), map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if resp.State != message.ToolResultSuccess || c.enters != 1 {
		t.Fatalf("enter execute: state=%s enters=%d", resp.State, c.enters)
	}
	c.enterErr = errors.New("cannot enter from bypass")
	resp, err = tool.Execute(context.Background(), map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if resp.State != message.ToolResultError {
		t.Fatalf("enter error state = %s, want error", resp.State)
	}
}

func TestExitPlanModeToolExecute(t *testing.T) {
	c := &fakePlanController{active: true, restore: permission.ModeDefault}
	tool := NewExitPlanModeTool(c)
	resp, err := tool.Execute(context.Background(), map[string]any{"plan_summary": "  "})
	if err != nil {
		t.Fatal(err)
	}
	if resp.State != message.ToolResultError || c.exits != 0 {
		t.Fatalf("blank summary: state=%s exits=%d, want error and no exit", resp.State, c.exits)
	}
	resp, err = tool.Execute(context.Background(), map[string]any{"plan_summary": "the plan"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.State != message.ToolResultSuccess || c.exits != 1 {
		t.Fatalf("exit execute: state=%s exits=%d", resp.State, c.exits)
	}
	c.exitErr = errors.New("host override")
	resp, err = tool.Execute(context.Background(), map[string]any{"plan_summary": "the plan"})
	if err != nil || resp.State != message.ToolResultError {
		t.Fatalf("exit error: state=%s err=%v", resp.State, err)
	}
}

func TestExitPlanModeToolCheckPermissions(t *testing.T) {
	c := &fakePlanController{restore: permission.ModeDefault}
	tool := NewExitPlanModeTool(c)
	d := tool.CheckPermissions(nil, permission.NewContext(permission.ModeExplore))
	if d.Behavior != permission.BehaviorDeny {
		t.Fatalf("inactive exit = %s, want deny", d.Behavior)
	}
	c.active = true
	d = tool.CheckPermissions(nil, permission.NewContext(permission.ModeDefault))
	if d.Behavior != permission.BehaviorAsk || !d.BypassImmune {
		t.Fatalf("active exit = %s bypassImmune=%v, want ask + bypass-immune", d.Behavior, d.BypassImmune)
	}
}

func TestPlanModeToolsNilControllerPanics(t *testing.T) {
	for _, ctor := range []func(PlanModeController) Tool{NewEnterPlanModeTool, NewExitPlanModeTool} {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatal("expected panic on nil controller")
				}
			}()
			ctor(nil)
		}()
	}
}
