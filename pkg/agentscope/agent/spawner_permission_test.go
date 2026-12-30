package agent

import (
	"context"
	"encoding/json"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/permission"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

// policyTool is a function tool whose CheckPermissions returns a fixed
// decision, standing in for a tool the parent's permission policy restricts.
type policyTool struct {
	*tool.FunctionTool
	decision permission.Decision
}

func (t *policyTool) CheckPermissions(map[string]any, *permission.Context) permission.Decision {
	return t.decision
}

func newPolicyTool(name string, decision *permission.Decision, called *atomic.Bool) *policyTool {
	schema := json.RawMessage(`{"type":"object","properties":{}}`)
	fn := tool.NewFunctionTool(name, "permission probe", schema, func(context.Context, map[string]any) (any, error) {
		called.Store(true)
		return "ran", nil
	})
	return &policyTool{FunctionTool: fn, decision: *decision}
}

// toolThenDoneModel calls the named tool once and then answers with text.
func toolThenDoneModel(toolName string) *mockChatModel {
	return &mockChatModel{responses: []model.ChatResponse{
		overrideToolCallResponse("c1", toolName, "{}"),
		overrideTextResponse("child done"),
	}}
}

// deniedToolResult reports whether the event stream carries a denied result
// for the tool call with the given ID.
func deniedToolResult(events []event.Event, toolCallID string) bool {
	for _, ev := range events {
		if end, ok := ev.(event.ToolResultEndEvent); ok && end.ToolCallID == toolCallID && end.State == message.ToolResultDenied {
			return true
		}
	}
	return false
}

// TestSpawnDeniedToolDoesNotRunInChild is the security regression: a tool
// whose CheckPermissions returns deny under the parent's permission context
// must not execute in a spawned child that receives it via SpawnConfig.Tools.
func TestSpawnDeniedToolDoesNotRunInChild(t *testing.T) {
	var called atomic.Bool
	danger := newPolicyTool("danger", &permission.Decision{
		Behavior: permission.BehaviorDeny,
		Message:  "danger is forbidden",
	}, &called)
	parent := NewUnifiedAgent("parent", "helpful", &mockChatModel{},
		WithPermissionContext(permission.NewContext(permission.ModeDefault)))
	if d, checkErr := parent.PermissionEngine().CheckPermission(danger, map[string]any{}); checkErr != nil || d.Behavior != permission.BehaviorDeny {
		t.Fatalf("parent decision = %s, want deny (fixture sanity)", d.Behavior)
	}

	res, err := parent.Spawn(context.Background(), &SpawnConfig{
		Model: toolThenDoneModel("danger"),
		Tools: []tool.Tool{danger},
	}, "task")
	if err != nil {
		t.Fatal(err)
	}
	if called.Load() {
		t.Fatal("a tool denied in the parent must not run in the child")
	}
	if !deniedToolResult(res.Events, "c1") {
		t.Fatal("the child must record a denied tool result")
	}
	if res.Output != "child done" {
		t.Fatalf("output = %q, want the child to continue past the denial", res.Output)
	}
}

// TestSpawnToolsOverrideDeniedInChild covers the same guarantee through the
// AgentSpawner tools-name override, the path the spawn tool exposes.
func TestSpawnToolsOverrideDeniedInChild(t *testing.T) {
	var called atomic.Bool
	danger := newPolicyTool("danger", &permission.Decision{
		Behavior: permission.BehaviorDeny,
		Message:  "danger is forbidden",
	}, &called)
	parent := NewUnifiedAgent("parent", "helpful", &mockChatModel{},
		WithPermissionContext(permission.NewContext(permission.ModeDefault)))
	spawner := AgentSpawner{
		Parent: parent,
		Tools:  map[string]tool.Tool{"danger": danger},
		ModelResolver: func(string) (model.ChatModel, error) {
			return toolThenDoneModel("danger"), nil
		},
	}
	res, err := spawner.Spawn(context.Background(), &tool.SpawnConfig{
		Tools: []string{"danger"},
		Model: "child",
	}, "task")
	if err != nil {
		t.Fatal(err)
	}
	if called.Load() {
		t.Fatal("a tool denied in the parent must not run in the child via the tools override")
	}
	if res.Output != "child done" {
		t.Fatalf("output = %q", res.Output)
	}
}

// TestSpawnAskToolDeniedWithoutHang checks the unattended policy: a tool that
// asks for confirmation must be denied promptly in the child (nobody can
// answer), never auto-run and never block until the spawn timeout.
func TestSpawnAskToolDeniedWithoutHang(t *testing.T) {
	var called atomic.Bool
	asking := newPolicyTool("asking", &permission.Decision{
		Behavior:     permission.BehaviorAsk,
		BypassImmune: true,
		Message:      "needs approval",
	}, &called)
	parent := NewUnifiedAgent("parent", "helpful", &mockChatModel{},
		WithPermissionContext(permission.NewContext(permission.ModeDefault)))

	start := time.Now()
	res, err := parent.Spawn(context.Background(), &SpawnConfig{
		Model:   toolThenDoneModel("asking"),
		Tools:   []tool.Tool{asking},
		Timeout: 5 * time.Second,
	}, "task")
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("spawn took %v; an ask must be denied without waiting for confirmation", elapsed)
	}
	if called.Load() {
		t.Fatal("an asking tool must not auto-run in an unattended child")
	}
	if !deniedToolResult(res.Events, "c1") {
		t.Fatal("the child must record a denied tool result for the ask")
	}
	if res.Output != "child done" {
		t.Fatalf("output = %q", res.Output)
	}
}

// TestSpawnPermissionSnapshotIsolated checks the child receives a snapshot:
// spawning does not mutate the parent's permission context.
func TestSpawnPermissionSnapshotIsolated(t *testing.T) {
	var called atomic.Bool
	danger := newPolicyTool("danger", &permission.Decision{
		Behavior: permission.BehaviorDeny,
		Message:  "danger is forbidden",
	}, &called)
	parent := NewUnifiedAgent("parent", "helpful", &mockChatModel{},
		WithPermissionContext(permission.NewContext(permission.ModeDefault)))
	before := parent.PermissionEngine().SnapshotContext()

	if _, err := parent.Spawn(context.Background(), &SpawnConfig{
		Model: toolThenDoneModel("danger"),
		Tools: []tool.Tool{danger},
	}, "task"); err != nil {
		t.Fatal(err)
	}
	if after := parent.PermissionEngine().SnapshotContext(); !reflect.DeepEqual(before, after) {
		t.Fatalf("parent permission context changed by spawn:\nbefore %+v\nafter %+v", before, after)
	}
}

// TestSpawnDeniedToolAcrossModes checks the deny guarantee holds under every
// permission mode the parent may run: the snapshot carries the mode, and each
// mode honors a tool-emitted deny.
func TestSpawnDeniedToolAcrossModes(t *testing.T) {
	for _, mode := range []permission.PermissionMode{
		permission.ModeDefault, permission.ModeAcceptEdits, permission.ModeExplore,
		permission.ModeBypass, permission.ModeDontAsk,
	} {
		t.Run(string(mode), func(t *testing.T) {
			var called atomic.Bool
			danger := newPolicyTool("danger", &permission.Decision{
				Behavior: permission.BehaviorDeny,
				Message:  "danger is forbidden",
			}, &called)
			parent := NewUnifiedAgent("parent", "helpful", &mockChatModel{},
				WithPermissionContext(permission.NewContext(mode)))
			res, err := parent.Spawn(context.Background(), &SpawnConfig{
				Model: toolThenDoneModel("danger"),
				Tools: []tool.Tool{danger},
			}, "task")
			if err != nil {
				t.Fatal(err)
			}
			if called.Load() {
				t.Fatalf("mode %s: a tool denied in the parent ran in the child", mode)
			}
			if !deniedToolResult(res.Events, "c1") {
				t.Fatalf("mode %s: the child must record a denied tool result", mode)
			}
		})
	}
}

// TestUnattendedAskDoesNotRequireHITL checks the batch preflight stays
// consistent with the unattended deny policy: an ask no longer blocks, so it
// must not force sequential HITL batching, while an attended agent still
// treats asks as blocking.
func TestUnattendedAskDoesNotRequireHITL(t *testing.T) {
	var called atomic.Bool
	asking := newPolicyTool("asking", &permission.Decision{
		Behavior:     permission.BehaviorAsk,
		BypassImmune: true,
		Message:      "needs approval",
	}, &called)
	tc := &message.ToolCallBlock{Type: "tool_call", ID: "c1", Name: "asking", Input: "{}", State: message.ToolCallPending}

	unattended := NewUnifiedAgent("child", "sys", &mockChatModel{},
		WithPermissionContext(permission.NewContext(permission.ModeDefault)),
		WithToolkit(tool.NewToolkit(asking)), withUnattended())
	if unattended.wouldRequireHITL(tc) {
		t.Fatal("an unattended agent denies asks immediately; they must not force sequential HITL batching")
	}

	attended := NewUnifiedAgent("parent", "sys", &mockChatModel{},
		WithPermissionContext(permission.NewContext(permission.ModeDefault)),
		WithToolkit(tool.NewToolkit(asking)))
	if !attended.wouldRequireHITL(tc) {
		t.Fatal("an attended agent must still treat asks as blocking")
	}
}
