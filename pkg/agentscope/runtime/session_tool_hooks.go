package runtime

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/loop"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

// hookToolExecutor wraps the session loop's ToolExecutor so tool events fire
// where tools actually execute. loop.Hook notifications are advisory (they
// return no error), so blocking pre_tool_use hooks are enforced here instead:
// a failing pre hook stops the call before the inner executor sees it, and the
// block surfaces to the model as an error tool result. post_tool_use fires
// after execution and is advisory — the tool already ran, so its hook errors
// are ignored (matching the subagent lifecycle hooks).
//
// SessionEngine installs this wrapper around the configured ToolExecutor; a
// loop built outside a SessionEngine does not fire tool events unless its host
// wraps the executor itself.
type hookToolExecutor struct {
	inner     loop.ToolExecutor
	hooks     *SessionHookManager
	sessionID string
}

// Execute runs one call through the pre/post tool hooks and the inner executor.
func (e *hookToolExecutor) Execute(ctx context.Context, call message.ToolCallBlock) (*tool.ToolResponse, error) { //nolint:gocritic // loop.ToolExecutor interface
	if err := e.firePreToolUse(&call); err != nil {
		return nil, err
	}
	resp, err := e.inner.Execute(ctx, call)
	e.firePostToolUse(&call, resp, err)
	return resp, err
}

// BatchExecute fires pre_tool_use for every call in order, hands the admitted
// calls to the inner executor as one batch (preserving its batching), then
// fires post_tool_use for the executed calls. Blocked calls get an error
// result in their original position and never reach the inner executor.
func (e *hookToolExecutor) BatchExecute(ctx context.Context, calls []message.ToolCallBlock) []*loop.ToolResult {
	results := make([]*loop.ToolResult, len(calls))
	admitted := make([]message.ToolCallBlock, 0, len(calls))
	admittedIdx := make([]int, 0, len(calls))
	for i, call := range calls {
		if err := e.firePreToolUse(&calls[i]); err != nil {
			results[i] = &loop.ToolResult{Call: call, Err: err}
			continue
		}
		admitted = append(admitted, call)
		admittedIdx = append(admittedIdx, i)
	}
	if len(admitted) == 0 {
		return results
	}
	inner := e.inner.BatchExecute(ctx, admitted)
	for j, idx := range admittedIdx {
		if j < len(inner) && inner[j] != nil {
			results[idx] = inner[j]
		} else {
			// A well-behaved executor returns one result per call in order;
			// report a violation instead of panicking or dropping the call.
			results[idx] = &loop.ToolResult{
				Call: calls[idx],
				Err:  fmt.Errorf("runtime: tool executor returned no result for tool %q", calls[idx].Name),
			}
		}
		e.firePostToolUse(&calls[idx], results[idx].Response, results[idx].Err)
	}
	return results
}

func (e *hookToolExecutor) firePreToolUse(call *message.ToolCallBlock) error {
	if err := e.hooks.Fire(HookPreToolUse, e.toolPayload(call)); err != nil {
		return fmt.Errorf("runtime: pre_tool_use hook blocked tool %q: %w", call.Name, err)
	}
	return nil
}

func (e *hookToolExecutor) firePostToolUse(call *message.ToolCallBlock, resp *tool.ToolResponse, execErr error) {
	payload := e.toolPayload(call)
	if execErr != nil {
		payload["error"] = execErr.Error()
	}
	if resp != nil {
		payload["response"] = resp
	}
	_ = e.hooks.Fire(HookPostToolUse, payload)
}

// toolPayload builds the hook payload for a call. Input is the raw JSON
// argument string; embed it as an object when it parses so hooks can inspect
// fields directly, and fall back to the plain string otherwise.
func (e *hookToolExecutor) toolPayload(call *message.ToolCallBlock) map[string]any {
	payload := map[string]any{
		"session_id":   e.sessionID,
		"tool_name":    call.Name,
		"tool_call_id": call.ID,
	}
	if json.Valid([]byte(call.Input)) {
		payload["input"] = json.RawMessage(call.Input)
	} else {
		payload["input"] = call.Input
	}
	return payload
}
