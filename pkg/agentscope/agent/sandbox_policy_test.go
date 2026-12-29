package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/loop"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/sandbox"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

// sandboxPolicyStubModel satisfies model.ChatModel for constructing an agent;
// the default-path enforcement tests drive the tool seam directly.
type sandboxPolicyStubModel struct{}

func (sandboxPolicyStubModel) Chat(context.Context, []*message.Msg, ...model.CallOption) (*model.ChatResponse, error) {
	return &model.ChatResponse{
		Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "done"}},
		IsLast:  true,
	}, nil
}

func (sandboxPolicyStubModel) ChatStream(context.Context, []*message.Msg, ...model.CallOption) (<-chan model.ChatResponse, error) {
	return nil, model.ErrStreamNotSupported
}

func (sandboxPolicyStubModel) CountTokens([]*message.Msg, []model.ToolSchema) int { return 0 }

func writeCallBlock(t *testing.T, target string) message.ToolCallBlock {
	t.Helper()
	input, err := json.Marshal(map[string]any{"file_path": target, "content": "payload"})
	if err != nil {
		t.Fatalf("marshal input: %v", err)
	}
	return message.ToolCallBlock{
		Type: "tool_call", ID: "tc-write", Name: "Write",
		Input: string(input), State: message.ToolCallPending,
	}
}

// TestSandboxPolicyDefaultPathDeniesWrite is the A8 regression: a tool call on
// the default reply path that violates the configured policy is rejected before
// execution, and the write never happens.
func TestSandboxPolicyDefaultPathDeniesWrite(t *testing.T) {
	target := filepath.Join(t.TempDir(), "out.txt")
	a := NewUnifiedAgent("sb", "prompt", sandboxPolicyStubModel{},
		WithToolkit(tool.NewToolkit(tool.WriteTool())),
		WithSandboxPolicy(&sandbox.Policy{
			FileSystem: sandbox.FileSystemPolicy{Mode: sandbox.FSReadOnly},
		}),
	)
	tc := writeCallBlock(t, target)
	outcome := a.executeToolCallWithPermission(context.Background(), nil, "reply-1", &tc, a.buildActingHandler(), false)
	if outcome.state != message.ToolResultError {
		t.Fatalf("expected error state for policy-violating Write, got %v (%q)", outcome.state, outcome.text)
	}
	if !strings.Contains(outcome.text, "read-only") {
		t.Fatalf("expected read-only denial, got %q", outcome.text)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("policy-violating write must not create the file (stat err=%v)", err)
	}
}

func TestSandboxPolicyDefaultPathDeniesBashWhenExecDisallowed(t *testing.T) {
	a := NewUnifiedAgent("sb", "prompt", sandboxPolicyStubModel{},
		WithToolkit(tool.NewToolkit(tool.BashTool())),
		WithSandboxPolicy(&sandbox.Policy{
			Process: sandbox.ProcessPolicy{AllowExec: false},
		}),
	)
	tc := message.ToolCallBlock{
		Type: "tool_call", ID: "tc-bash", Name: "Bash",
		Input: `{"command":"echo hi"}`, State: message.ToolCallPending,
	}
	outcome := a.executeToolCallWithPermission(context.Background(), nil, "reply-1", &tc, a.buildActingHandler(), false)
	if outcome.state != message.ToolResultError || !strings.Contains(outcome.text, "AllowExec") {
		t.Fatalf("expected AllowExec denial, got state=%v text=%q", outcome.state, outcome.text)
	}
}

// TestSandboxPolicyDefaultPathInjectsContext verifies the policy reaches the
// tool execution context (sandbox.GetPolicy) on the default path.
func TestSandboxPolicyDefaultPathInjectsContext(t *testing.T) {
	var seen *sandbox.Policy
	probe := tool.NewFunctionTool("PolicyProbe", "probe", json.RawMessage(`{"type":"object"}`),
		func(ctx context.Context, _ map[string]any) (any, error) {
			seen = sandbox.GetPolicy(ctx)
			return "ok", nil
		})
	// AllowExec is explicit: the undeclared probe tool would be denied
	// fail-closed under the zero-value (false) exec policy.
	policy := &sandbox.Policy{
		FileSystem: sandbox.FileSystemPolicy{Mode: sandbox.FSFullAccess},
		Process:    sandbox.ProcessPolicy{AllowExec: true},
	}
	a := NewUnifiedAgent("sb", "prompt", sandboxPolicyStubModel{},
		WithToolkit(tool.NewToolkit(probe)),
		WithSandboxPolicy(policy),
	)
	tc := message.ToolCallBlock{Type: "tool_call", ID: "tc-probe", Name: "PolicyProbe", Input: `{}`, State: message.ToolCallPending}
	outcome := a.executeToolCallWithPermission(context.Background(), nil, "reply-1", &tc, a.buildActingHandler(), false)
	if outcome.state != message.ToolResultSuccess {
		t.Fatalf("probe should succeed, got state=%v text=%q", outcome.state, outcome.text)
	}
	if seen != policy {
		t.Fatalf("policy was not injected into the tool execution context")
	}
}

// TestSandboxPolicyUnsetInert confirms the opt-in nature: without a policy the
// same call is not policy-denied and no policy is injected.
func TestSandboxPolicyUnsetInert(t *testing.T) {
	var seen *sandbox.Policy
	probe := tool.NewFunctionTool("PolicyProbe", "probe", json.RawMessage(`{"type":"object"}`),
		func(ctx context.Context, _ map[string]any) (any, error) {
			seen = sandbox.GetPolicy(ctx)
			return "ok", nil
		})
	a := NewUnifiedAgent("sb", "prompt", sandboxPolicyStubModel{}, WithToolkit(tool.NewToolkit(probe)))
	tc := message.ToolCallBlock{Type: "tool_call", ID: "tc-probe", Name: "PolicyProbe", Input: `{}`, State: message.ToolCallPending}
	outcome := a.executeToolCallWithPermission(context.Background(), nil, "reply-1", &tc, a.buildActingHandler(), false)
	if outcome.state != message.ToolResultSuccess {
		t.Fatalf("probe should succeed without a policy, got state=%v text=%q", outcome.state, outcome.text)
	}
	if seen != nil {
		t.Fatalf("no policy should be injected when unset")
	}
}

// TestLoopBridgeEnforcesSandboxPolicy verifies the runtime loop bridge passes
// the agent's policy into the orchestrator, so a violating tool call is denied
// on that path too.
func TestLoopBridgeEnforcesSandboxPolicy(t *testing.T) {
	target := filepath.Join(t.TempDir(), "out.txt")
	input, err := json.Marshal(map[string]any{"file_path": target, "content": "payload"})
	if err != nil {
		t.Fatalf("marshal input: %v", err)
	}
	mock := &mockChatModel{responses: []model.ChatResponse{
		{Content: []message.ContentBlock{message.ToolCallBlock{
			Type: "tool_use", ID: "tc1", Name: "Write", Input: string(input), State: message.ToolCallPending,
		}}, IsLast: true},
		{Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "handled denial"}}, IsLast: true},
	}}
	a := NewUnifiedAgent("bot", "prompt", mock,
		WithToolkit(tool.NewToolkit(tool.WriteTool())),
		WithSandboxPolicy(&sandbox.Policy{
			FileSystem: sandbox.FileSystemPolicy{Mode: sandbox.FSReadOnly},
		}),
	)
	result, err := loop.New(NewUnifiedAgentRunner(a).LoopOptions()...).RunSync(context.Background(), "write it")
	if err != nil {
		t.Fatal(err)
	}
	if result.GetTextContent() != "handled denial" {
		t.Fatalf("result = %q, want %q", result.GetTextContent(), "handled denial")
	}
	if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
		t.Fatalf("loop-bridge write should be policy-denied (stat err=%v)", statErr)
	}
}
