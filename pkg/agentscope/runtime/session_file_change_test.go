package runtime

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/config"
)

func TestHookFileChangeEventName(t *testing.T) {
	if HookFileChange.String() != "file_change" {
		t.Fatalf("HookFileChange.String() = %q, want file_change", HookFileChange.String())
	}
	if HookFileChange != HookSubagentEnd+1 {
		t.Fatal("HookFileChange must be appended after the existing events")
	}
	if HookSessionStart != 0 || HookPreToolUse != 4 || HookSubagentEnd != 8 {
		t.Fatal("existing SessionHookEvent values must not shift")
	}
}

func TestFireFileChangePayload(t *testing.T) {
	se := NewSessionEngine(SessionEngineConfig{})
	var gotEvent SessionHookEvent
	var gotPayload map[string]any
	se.Hooks().Register(&FuncHook{
		Fn: func(e SessionHookEvent, payload any) error {
			gotEvent = e
			gotPayload, _ = payload.(map[string]any)
			return nil
		},
		Evts: []SessionHookEvent{HookFileChange},
	})
	paths := []string{"a.go", "b.txt"}
	if err := se.FireFileChange(paths); err != nil {
		t.Fatal(err)
	}
	if gotEvent != HookFileChange {
		t.Fatalf("event = %v, want file_change", gotEvent)
	}
	if gotPayload["session_id"] != se.ID() {
		t.Fatalf("session_id = %v, want %s", gotPayload["session_id"], se.ID())
	}
	gotPaths, ok := gotPayload["paths"].([]string)
	if !ok || len(gotPaths) != 2 || gotPaths[0] != "a.go" || gotPaths[1] != "b.txt" {
		t.Fatalf("paths = %v, want [a.go b.txt]", gotPayload["paths"])
	}
	paths[0] = "mutated.go"
	if gotPaths[0] != "a.go" {
		t.Fatal("payload must copy the caller's paths slice")
	}
}

func TestFireFileChangeHookError(t *testing.T) {
	se := NewSessionEngine(SessionEngineConfig{})
	wantErr := errors.New("watcher failed")
	se.Hooks().Register(&FuncHook{
		Fn:   func(SessionHookEvent, any) error { return wantErr },
		Evts: []SessionHookEvent{HookFileChange},
	})
	if err := se.FireFileChange([]string{"a.go"}); !errors.Is(err, wantErr) {
		t.Fatalf("FireFileChange must surface hook errors, got %v", err)
	}
}

func TestFireFileChangeCommandHook(t *testing.T) {
	skipWithoutPOSIXShell(t)
	path := filepath.Join(t.TempDir(), "payload.json")
	se := NewSessionEngine(SessionEngineConfig{
		Hooks: map[string][]config.HookConfig{
			"file_change": {{Command: "cat > '" + path + "'", Timeout: 5}},
		},
	})
	if err := se.FireFileChange([]string{"main.go"}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Event   string         `json:"event"`
		Payload map[string]any `json:"payload"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("stdin must be JSON: %v (%s)", err, data)
	}
	if got.Event != "file_change" {
		t.Fatalf("event = %q, want file_change", got.Event)
	}
	paths, ok := got.Payload["paths"].([]any)
	if !ok || len(paths) != 1 || paths[0] != "main.go" {
		t.Fatalf("payload paths = %v, want [main.go]", got.Payload["paths"])
	}
	if got.Payload["session_id"] != se.ID() {
		t.Fatalf("session_id = %v, want %s", got.Payload["session_id"], se.ID())
	}
}
