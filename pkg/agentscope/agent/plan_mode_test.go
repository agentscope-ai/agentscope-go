package agent

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/permission"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

type planWriteTool struct {
	tool.BaseTool
	executions atomic.Int32
}

func (t *planWriteTool) Execute(context.Context, map[string]any) (*tool.ToolResponse, error) {
	t.executions.Add(1)
	return tool.NewTextResponse("written"), nil
}

func planCall(id, name, input string) model.ChatResponse {
	return model.ChatResponse{
		Content: []message.ContentBlock{
			message.ToolCallBlock{Type: "tool_call", ID: id, Name: name, Input: input, State: message.ToolCallPending},
		},
		IsLast: true,
	}
}

func TestPlanModeEndToEndReadOnlyAndApprovedExit(t *testing.T) {
	writer := &planWriteTool{BaseTool: tool.BaseTool{
		ToolName:        "write_file",
		ToolDescription: "writes a file",
		ToolSchema:      json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
	}}
	mock := &mockChatModel{responses: []model.ChatResponse{
		planCall("tc_enter", "enter_plan_mode", `{}`),
		planCall("tc_w1", "write_file", `{"path":"/tmp/a"}`),
		planCall("tc_exit1", "exit_plan_mode", `{"plan_summary":"draft one"}`),
		planCall("tc_exit2", "exit_plan_mode", `{"plan_summary":"draft two"}`),
		planCall("tc_w2", "write_file", `{"path":"/tmp/b"}`),
		{Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "done"}}, IsLast: true},
	}}
	tk := tool.NewToolkit(writer)
	permCtx := permission.NewContext(permission.ModeDefault)
	// Entering only narrows permissions; let it proceed without a prompt.
	permCtx.AllowRules["enter_plan_mode"] = []permission.Rule{{ToolName: "enter_plan_mode", Behavior: permission.BehaviorAllow}}

	a := NewUnifiedAgent("plan-agent", "sys", mock,
		WithToolkit(tk),
		WithPermissionContext(permCtx),
		WithPlanModeTools(),
		WithReactConfig(ReactConfig{MaxIters: 10}),
	)
	if a.PlanMode() == nil {
		t.Fatal("PlanMode controller not wired")
	}

	ch, err := a.ReplyStream(context.Background(), "plan then write")
	if err != nil {
		t.Fatal(err)
	}
	var confirmNames []string
	var writesAtFirstExit int32
	exitConfirms := 0
	for evt := range ch {
		confirm, ok := evt.(event.RequireUserConfirmEvent)
		if !ok {
			continue
		}
		call := confirm.ToolCalls[0]
		confirmNames = append(confirmNames, call.Name)
		approved := true
		switch call.Name {
		case "exit_plan_mode":
			exitConfirms++
			if exitConfirms == 1 {
				// The explore-mode write must already have been denied
				// without executing and without a prompt.
				writesAtFirstExit = writer.executions.Load()
				approved = false
			}
		case "write_file":
			approved = true
		}
		state := message.ToolCallAllowed
		if !approved {
			state = message.ToolCallPending
		}
		call.State = state
		a.SubmitUserConfirm(&event.UserConfirmResultEvent{
			ConfirmResults: []event.ConfirmResult{{Confirmed: approved, ToolCall: call}},
		})
	}

	if writesAtFirstExit != 0 {
		t.Fatalf("explore-mode write executed %d times before approval, want 0", writesAtFirstExit)
	}
	want := []string{"exit_plan_mode", "exit_plan_mode", "write_file"}
	if len(confirmNames) != len(want) {
		t.Fatalf("confirmations = %v, want %v", confirmNames, want)
	}
	for i := range want {
		if confirmNames[i] != want[i] {
			t.Fatalf("confirmations = %v, want %v", confirmNames, want)
		}
	}
	if got := writer.executions.Load(); got != 1 {
		t.Fatalf("write executions = %d, want 1 (only the approved post-exit write)", got)
	}
	if a.PlanMode().Active() {
		t.Fatal("plan mode still active after approved exit")
	}
	if mode := a.engine.Mode(); mode != permission.ModeDefault {
		t.Fatalf("mode after exit = %q, want default", mode)
	}
}

func TestPlanModeToolsRequirePermissionContext(t *testing.T) {
	mock := &mockChatModel{}
	tk := tool.NewToolkit()
	a := NewUnifiedAgent("no-engine", "sys", mock, WithToolkit(tk), WithPlanModeTools())
	if a.PlanMode() != nil {
		t.Fatal("controller created without a permission engine")
	}
	if tk.Get("enter_plan_mode") != nil || tk.Get("exit_plan_mode") != nil {
		t.Fatal("plan-mode tools registered without a permission engine")
	}
}

func TestPlanModeAccessorNilWithoutOption(t *testing.T) {
	a := NewUnifiedAgent("plain", "sys", &mockChatModel{}, WithPermissionContext(permission.NewContext(permission.ModeDefault)))
	if a.PlanMode() != nil {
		t.Fatal("PlanMode non-nil without WithPlanModeTools")
	}
}
