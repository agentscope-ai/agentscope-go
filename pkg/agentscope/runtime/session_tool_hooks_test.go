package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/agenttest"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/config"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/loop"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/permission"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

// recordingTool is a real tool.Tool run through a Toolkit and Orchestrator,
// so the tests exercise the production execution path, not a stub executor.
type recordingTool struct {
	mu     sync.Mutex
	inputs []map[string]any
}

func (t *recordingTool) Name() string        { return "echo_tool" }
func (t *recordingTool) Description() string { return "records its inputs" }
func (t *recordingTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}}}`)
}
func (t *recordingTool) CheckPermissions(map[string]any, *permission.Context) permission.Decision {
	return permission.Decision{Behavior: permission.BehaviorAllow}
}
func (t *recordingTool) CheckReadOnly(map[string]any) bool                    { return true }
func (t *recordingTool) MatchRule(string, map[string]any) bool                { return true }
func (t *recordingTool) GenerateSuggestions(map[string]any) []permission.Rule { return nil }
func (t *recordingTool) Execute(_ context.Context, input map[string]any) (*tool.ToolResponse, error) {
	t.mu.Lock()
	t.inputs = append(t.inputs, input)
	t.mu.Unlock()
	return tool.NewTextResponse("ran"), nil
}
func (t *recordingTool) IsConcurrencySafe() bool { return true }
func (t *recordingTool) IsReadOnly() bool        { return true }
func (t *recordingTool) IsExternalTool() bool    { return false }

func (t *recordingTool) count() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.inputs)
}

func toolCallResponse(calls ...message.ToolCallBlock) *model.ChatResponse {
	content := make([]message.ContentBlock, len(calls))
	for i, call := range calls {
		content[i] = call
	}
	return &model.ChatResponse{Content: content, IsLast: true}
}

func echoToolCall(id, text string) message.ToolCallBlock {
	return message.ToolCallBlock{
		Type:  "tool_use",
		ID:    id,
		Name:  "echo_tool",
		Input: `{"text":"` + text + `"}`,
		State: message.ToolCallPending,
	}
}

func newToolHookEngine(rec *recordingTool, responses ...*model.ChatResponse) *SessionEngine {
	tk := tool.NewToolkit(rec)
	orch := tool.NewOrchestrator(tool.OrchestratorConfig{Toolkit: tk})
	return NewSessionEngine(SessionEngineConfig{
		LoopOptions: []loop.Option{
			loop.WithModelCaller(agenttest.NewScriptedModelCaller(responses...)),
			loop.WithToolExecutor(orch),
			loop.WithSchemaProvider(tk),
			loop.WithMaxIters(5),
		},
	})
}

func runToolHookTurn(t *testing.T, se *SessionEngine, input string) []event.Event {
	t.Helper()
	var events []event.Event
	for ev := range se.SubmitMessage(context.Background(), input) {
		events = append(events, ev)
	}
	return events
}

func toolResultEnd(t *testing.T, events []event.Event, callID string) event.ToolResultEndEvent {
	t.Helper()
	for _, ev := range events {
		if end, ok := ev.(event.ToolResultEndEvent); ok && end.ToolCallID == callID {
			return end
		}
	}
	t.Fatalf("no ToolResultEnd event for call %q", callID)
	return event.ToolResultEndEvent{}
}

// Regression: pre_tool_use command hooks registered but nothing fired the
// event, so the documented ability to block a tool was dead config. This runs
// a tool call through SessionEngine + Toolkit + Orchestrator and requires the
// hook to actually stop the execution.
func TestSessionEnginePreToolUseHookBlocksTool(t *testing.T) {
	rec := &recordingTool{}
	se := newToolHookEngine(rec,
		toolCallResponse(echoToolCall("tc1", "hello")),
		&model.ChatResponse{Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "done"}}, IsLast: true},
	)
	se.Hooks().Register(&FuncHook{
		Fn:   func(SessionHookEvent, any) error { return errors.New("denied by policy") },
		Evts: []SessionHookEvent{HookPreToolUse},
	})
	events := runToolHookTurn(t, se, "run the tool")
	if rec.count() != 0 {
		t.Fatalf("a blocked tool must not execute, ran %d times", rec.count())
	}
	if end := toolResultEnd(t, events, "tc1"); end.State != message.ToolResultError {
		t.Fatalf("blocked call result state = %q, want error", end.State)
	}
	var blockText string
	for _, ev := range events {
		if delta, ok := ev.(event.ToolResultTextDeltaEvent); ok && delta.ToolCallID == "tc1" {
			blockText += delta.Delta
		}
	}
	if !strings.Contains(blockText, "pre_tool_use") || !strings.Contains(blockText, "denied by policy") {
		t.Fatalf("the block reason must surface to the model, got %q", blockText)
	}
}

func TestSessionEnginePreToolUseCommandHookBlocks(t *testing.T) {
	skipWithoutPOSIXShell(t)
	rec := &recordingTool{}
	se := newToolHookEngine(rec,
		toolCallResponse(echoToolCall("tc1", "hello")),
		&model.ChatResponse{Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "done"}}, IsLast: true},
	)
	if err := RegisterCommandHooks(se.Hooks(), map[string][]config.HookConfig{
		"pre_tool_use": {{Command: "exit 1", Timeout: 5}},
	}); err != nil {
		t.Fatal(err)
	}
	events := runToolHookTurn(t, se, "run the tool")
	if rec.count() != 0 {
		t.Fatalf("a failing pre_tool_use command must block the tool, ran %d times", rec.count())
	}
	if end := toolResultEnd(t, events, "tc1"); end.State != message.ToolResultError {
		t.Fatalf("blocked call result state = %q, want error", end.State)
	}
}

func TestSessionEnginePreToolUseCommandHookAllows(t *testing.T) {
	skipWithoutPOSIXShell(t)
	rec := &recordingTool{}
	se := newToolHookEngine(rec,
		toolCallResponse(echoToolCall("tc1", "hello")),
		&model.ChatResponse{Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "done"}}, IsLast: true},
	)
	if err := RegisterCommandHooks(se.Hooks(), map[string][]config.HookConfig{
		"pre_tool_use": {{Command: "exit 0", Timeout: 5}},
	}); err != nil {
		t.Fatal(err)
	}
	events := runToolHookTurn(t, se, "run the tool")
	if rec.count() != 1 {
		t.Fatalf("a passing pre_tool_use command must let the tool run, ran %d times", rec.count())
	}
	if end := toolResultEnd(t, events, "tc1"); end.State != message.ToolResultSuccess {
		t.Fatalf("call result state = %q, want success", end.State)
	}
}

func TestSessionEngineToolHooksFireAroundExecution(t *testing.T) {
	rec := &recordingTool{}
	var mu sync.Mutex
	var sequence []string
	note := func(step string) {
		mu.Lock()
		sequence = append(sequence, step)
		mu.Unlock()
	}
	wrapped := &observedTool{recordingTool: rec, note: func() { note("exec") }}
	tk := tool.NewToolkit(wrapped)
	orch := tool.NewOrchestrator(tool.OrchestratorConfig{Toolkit: tk})
	se := NewSessionEngine(SessionEngineConfig{
		LoopOptions: []loop.Option{
			loop.WithModelCaller(agenttest.NewScriptedModelCaller(
				toolCallResponse(echoToolCall("tc1", "hello")),
				&model.ChatResponse{Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "done"}}, IsLast: true},
			)),
			loop.WithToolExecutor(orch),
			loop.WithSchemaProvider(tk),
			loop.WithMaxIters(5),
		},
	})
	var prePayload, postPayload map[string]any
	se.Hooks().Register(&FuncHook{
		Fn: func(e SessionHookEvent, payload any) error {
			p, _ := payload.(map[string]any)
			switch e {
			case HookPreToolUse:
				prePayload = p
				note("pre")
			case HookPostToolUse:
				postPayload = p
				note("post")
			}
			return nil
		},
		Evts: []SessionHookEvent{HookPreToolUse, HookPostToolUse},
	})
	runToolHookTurn(t, se, "run the tool")
	mu.Lock()
	defer mu.Unlock()
	if len(sequence) != 3 || sequence[0] != "pre" || sequence[1] != "exec" || sequence[2] != "post" {
		t.Fatalf("hooks must fire around the real execution, got %v", sequence)
	}
	if prePayload["session_id"] != se.ID() || prePayload["tool_name"] != "echo_tool" || prePayload["tool_call_id"] != "tc1" {
		t.Fatalf("pre payload = %v", prePayload)
	}
	inputJSON, err := json.Marshal(prePayload["input"])
	if err != nil || !strings.Contains(string(inputJSON), `"text":"hello"`) {
		t.Fatalf("pre payload input must embed the arguments, got %v (%v)", prePayload["input"], err)
	}
	if postPayload["tool_call_id"] != "tc1" || postPayload["response"] == nil {
		t.Fatalf("post payload must carry the result, got %v", postPayload)
	}
	if _, hasErr := postPayload["error"]; hasErr {
		t.Fatalf("a successful execution must not report an error: %v", postPayload)
	}
}

// observedTool notes the moment the real execution happens.
type observedTool struct {
	*recordingTool
	note func()
}

func (t *observedTool) Execute(ctx context.Context, input map[string]any) (*tool.ToolResponse, error) {
	t.note()
	return t.recordingTool.Execute(ctx, input)
}

func TestSessionEngineToolHooksBatchPartialBlock(t *testing.T) {
	rec := &recordingTool{}
	se := newToolHookEngine(rec,
		toolCallResponse(echoToolCall("tc1", "first"), echoToolCall("tc2", "second")),
		&model.ChatResponse{Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "done"}}, IsLast: true},
	)
	var mu sync.Mutex
	var posted []string
	se.Hooks().Register(&FuncHook{
		Fn: func(e SessionHookEvent, payload any) error {
			p, _ := payload.(map[string]any)
			if e == HookPreToolUse && p["tool_call_id"] == "tc2" {
				return errors.New("tc2 is not allowed")
			}
			if e == HookPostToolUse {
				mu.Lock()
				posted = append(posted, p["tool_call_id"].(string))
				mu.Unlock()
			}
			return nil
		},
		Evts: []SessionHookEvent{HookPreToolUse, HookPostToolUse},
	})
	events := runToolHookTurn(t, se, "run both tools")
	if rec.count() != 1 {
		t.Fatalf("only the admitted call may execute, ran %d times", rec.count())
	}
	rec.mu.Lock()
	ranText := rec.inputs[0]["text"]
	rec.mu.Unlock()
	if ranText != "first" {
		t.Fatalf("executed call = %v, want the admitted tc1", ranText)
	}
	if end := toolResultEnd(t, events, "tc1"); end.State != message.ToolResultSuccess {
		t.Fatalf("tc1 state = %q, want success", end.State)
	}
	if end := toolResultEnd(t, events, "tc2"); end.State != message.ToolResultError {
		t.Fatalf("tc2 state = %q, want error", end.State)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(posted) != 1 || posted[0] != "tc1" {
		t.Fatalf("post_tool_use must fire only for executed calls, got %v", posted)
	}
}

func TestSessionEnginePostToolUseErrorAdvisory(t *testing.T) {
	rec := &recordingTool{}
	se := newToolHookEngine(rec,
		toolCallResponse(echoToolCall("tc1", "hello")),
		&model.ChatResponse{Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "done"}}, IsLast: true},
	)
	se.Hooks().Register(&FuncHook{
		Fn:   func(SessionHookEvent, any) error { return errors.New("post hook failed") },
		Evts: []SessionHookEvent{HookPostToolUse},
	})
	events := runToolHookTurn(t, se, "run the tool")
	if rec.count() != 1 {
		t.Fatalf("the tool already ran; a post hook must not undo it, ran %d times", rec.count())
	}
	if end := toolResultEnd(t, events, "tc1"); end.State != message.ToolResultSuccess {
		t.Fatalf("a post hook error must not change the tool result, state = %q", end.State)
	}
}

func TestSessionEngineToolHookInputNonJSON(t *testing.T) {
	rec := &recordingTool{}
	call := echoToolCall("tc1", "hello")
	call.Input = "not json"
	se := newToolHookEngine(rec,
		toolCallResponse(call),
		&model.ChatResponse{Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "done"}}, IsLast: true},
	)
	var gotInput any
	se.Hooks().Register(&FuncHook{
		Fn: func(_ SessionHookEvent, payload any) error {
			p, _ := payload.(map[string]any)
			gotInput = p["input"]
			return nil
		},
		Evts: []SessionHookEvent{HookPreToolUse},
	})
	runToolHookTurn(t, se, "run the tool")
	if gotInput != "not json" {
		t.Fatalf("non-JSON input must fall back to the plain string, got %v", gotInput)
	}
}

// The loop drives BatchExecute, but loop.ToolExecutor also exposes Execute for
// single calls; exercise that entry point through a real orchestrator too.
func TestHookToolExecutorExecutePath(t *testing.T) {
	rec := &recordingTool{}
	tk := tool.NewToolkit(rec)
	orch := tool.NewOrchestrator(tool.OrchestratorConfig{Toolkit: tk})
	hooks := NewSessionHookManager()
	wrapped := &hookToolExecutor{inner: orch, hooks: hooks, sessionID: "s-exec"}
	call := echoToolCall("tc1", "hello")

	var blocked bool
	var postPayload map[string]any
	hooks.Register(&FuncHook{
		Fn: func(e SessionHookEvent, payload any) error {
			if e == HookPreToolUse && blocked {
				return errors.New("denied")
			}
			if e == HookPostToolUse {
				postPayload, _ = payload.(map[string]any)
			}
			return nil
		},
		Evts: []SessionHookEvent{HookPreToolUse, HookPostToolUse},
	})

	resp, err := wrapped.Execute(context.Background(), call)
	if err != nil || resp == nil || rec.count() != 1 {
		t.Fatalf("admitted Execute must run the tool: resp=%v err=%v runs=%d", resp, err, rec.count())
	}
	if postPayload["tool_call_id"] != "tc1" || postPayload["response"] == nil {
		t.Fatalf("post hook must fire after Execute, got %v", postPayload)
	}

	blocked = true
	resp, err = wrapped.Execute(context.Background(), call)
	if err == nil || resp != nil || rec.count() != 1 {
		t.Fatalf("blocked Execute must not run the tool: resp=%v err=%v runs=%d", resp, err, rec.count())
	}
	if !strings.Contains(err.Error(), "pre_tool_use") {
		t.Fatalf("block error must name the hook, got %v", err)
	}
}

// erroringExecutor fails every call, to cover the post-hook error payload.
type erroringExecutor struct{}

func (erroringExecutor) Execute(context.Context, message.ToolCallBlock) (*tool.ToolResponse, error) { //nolint:gocritic // loop.ToolExecutor interface
	return nil, errors.New("tool exploded")
}
func (e erroringExecutor) BatchExecute(ctx context.Context, calls []message.ToolCallBlock) []*loop.ToolResult {
	var results []*loop.ToolResult
	for _, call := range calls {
		resp, err := e.Execute(ctx, call)
		results = append(results, &loop.ToolResult{Call: call, Response: resp, Err: err})
	}
	return results
}

func TestHookToolExecutorPostPayloadCarriesError(t *testing.T) {
	hooks := NewSessionHookManager()
	wrapped := &hookToolExecutor{inner: erroringExecutor{}, hooks: hooks, sessionID: "s-err"}
	var postPayload map[string]any
	hooks.Register(&FuncHook{
		Fn: func(_ SessionHookEvent, payload any) error {
			postPayload, _ = payload.(map[string]any)
			return nil
		},
		Evts: []SessionHookEvent{HookPostToolUse},
	})
	if _, err := wrapped.Execute(context.Background(), echoToolCall("tc1", "hello")); err == nil {
		t.Fatal("the execution error must surface")
	}
	if postPayload["error"] != "tool exploded" {
		t.Fatalf("post payload must carry the execution error, got %v", postPayload)
	}
}

// shortResultExecutor violates the one-result-per-call contract; the wrapper
// must report an error result instead of panicking or dropping the call.
type shortResultExecutor struct{}

func (shortResultExecutor) Execute(context.Context, message.ToolCallBlock) (*tool.ToolResponse, error) { //nolint:gocritic // loop.ToolExecutor interface
	return tool.NewTextResponse("ok"), nil
}
func (shortResultExecutor) BatchExecute(context.Context, []message.ToolCallBlock) []*loop.ToolResult {
	return nil
}

func TestHookToolExecutorShortBatchResults(t *testing.T) {
	wrapped := &hookToolExecutor{inner: shortResultExecutor{}, hooks: NewSessionHookManager(), sessionID: "s-short"}
	results := wrapped.BatchExecute(context.Background(), []message.ToolCallBlock{echoToolCall("tc1", "hello")})
	if len(results) != 1 || results[0] == nil || results[0].Err == nil {
		t.Fatalf("a missing result must become an error result, got %+v", results)
	}
	if !strings.Contains(results[0].Err.Error(), "no result") {
		t.Fatalf("error must explain the contract violation, got %v", results[0].Err)
	}
}
