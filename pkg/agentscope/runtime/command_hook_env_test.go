package runtime

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/config"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/event"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/loop"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

func TestHookPayloadEnvValueBoundary(t *testing.T) {
	fits := maxHookEnvEntryBytes - len(hookPayloadEnvKey) - 1
	body := strings.Repeat("x", fits)
	if got := hookPayloadEnvValue([]byte(body)); got != body {
		t.Fatalf("an entry of exactly %d bytes must pass through, got %d bytes", maxHookEnvEntryBytes, len(got))
	}
	over := strings.Repeat("x", fits+1)
	got := hookPayloadEnvValue([]byte(over))
	if got == over {
		t.Fatal("an oversized entry must not be passed through")
	}
	if !strings.Contains(got, "stdin") {
		t.Fatalf("the marker must point at stdin, got %q", got)
	}
	if len(hookPayloadEnvKey)+1+len(got) > maxHookEnvEntryBytes {
		t.Fatal("the marker entry itself must fit the limit")
	}
}

// Regression: a ~200 KiB payload used to be copied whole into
// AGENTSCOPE_HOOK_PAYLOAD, so exec failed with "argument list too long" before
// the command could read stdin. stdin must stay the complete transport and the
// env copy must degrade to a marker instead of killing the command.
func TestCommandHookLargePayloadStdinAuthoritative(t *testing.T) {
	skipWithoutPOSIXShell(t)
	dir := t.TempDir()
	stdinPath := filepath.Join(dir, "stdin.json")
	envPath := filepath.Join(dir, "env.txt")
	hook, err := NewCommandHook(HookPreTurn, []config.HookConfig{
		{Command: "cat > '" + stdinPath + "'; printf '%s' \"$AGENTSCOPE_HOOK_PAYLOAD\" > '" + envPath + "'", Timeout: 10},
	})
	if err != nil {
		t.Fatal(err)
	}
	doc := strings.Repeat("large pasted document ", 10*1024) // ~220 KiB envelope
	if err := hook.On(HookPreTurn, map[string]any{"input": doc}); err != nil {
		t.Fatalf("a large payload must not prevent the hook from running: %v", err)
	}
	data, err := os.ReadFile(stdinPath)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Event   string         `json:"event"`
		Payload map[string]any `json:"payload"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("stdin must carry the complete JSON envelope: %v", err)
	}
	if got.Payload["input"] != doc {
		t.Fatalf("stdin payload truncated: %d bytes, want %d", len(got.Payload["input"].(string)), len(doc))
	}
	envData, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	envText := string(envData)
	if strings.Contains(envText, "large pasted document") {
		t.Fatal("the oversized envelope must not be copied into the environment")
	}
	if !strings.Contains(envText, "stdin") {
		t.Fatalf("env payload must carry a marker pointing at stdin, got %q", envText)
	}
}

// Regression: pre_turn treats a hook error as a veto, so a large pasted
// document used to abort the whole turn when exec failed on the env size.
func TestSessionEnginePreTurnLargeDocumentNotVetoed(t *testing.T) {
	skipWithoutPOSIXShell(t)
	path := filepath.Join(t.TempDir(), "pre_turn.json")
	mc := &seMockModelCaller{
		resp: &model.ChatResponse{
			Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "ok"}},
			IsLast:  true,
		},
	}
	se := NewSessionEngine(SessionEngineConfig{
		LoopOptions: []loop.Option{loop.WithModelCaller(mc), loop.WithMaxIters(1)},
		Hooks: map[string][]config.HookConfig{
			"pre_turn": {{Command: "cat > '" + path + "'", Timeout: 10}},
		},
	})
	input := strings.Repeat("x", 200*1024)
	var events []event.Event
	for ev := range se.SubmitMessage(context.Background(), input) {
		events = append(events, ev)
	}
	for _, ev := range events {
		if ce, ok := ev.(event.CustomEvent); ok && ce.Name == "turn.hook_error" {
			t.Fatalf("a large input must not veto the turn: %v", ce.Value)
		}
	}
	hasReplyEnd := false
	for _, ev := range events {
		if ev.GetEventType() == event.EventReplyEnd {
			hasReplyEnd = true
		}
	}
	if !hasReplyEnd {
		t.Fatal("the turn must complete after a large-payload pre_turn hook")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Payload map[string]any `json:"payload"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.Payload["input"] != input {
		t.Fatal("the pre_turn hook must receive the complete input on stdin")
	}
}
