package runtime

import (
	"strings"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/config"
)

// budget_warning has no automatic firing point, so accepting a command hook
// for it would be dead config. The constructors must reject it explicitly
// instead of silently registering a command that never runs.
func TestNewCommandHookRejectsBudgetWarning(t *testing.T) {
	_, err := NewCommandHook(HookBudgetWarning, []config.HookConfig{{Command: "exit 0"}})
	if err == nil {
		t.Fatal("budget_warning must be rejected while nothing fires it")
	}
	if !strings.Contains(err.Error(), "budget_warning") || !strings.Contains(err.Error(), "never run") {
		t.Fatalf("the error must explain why, got %v", err)
	}
}

func TestNewCommandHooksRejectsBudgetWarning(t *testing.T) {
	_, err := NewCommandHooks(map[string][]config.HookConfig{
		"budget_warning": {{Command: "exit 0"}},
	})
	if err == nil {
		t.Fatal("settings hooks for budget_warning must be rejected")
	}
	if err := RegisterCommandHooks(NewSessionHookManager(), map[string][]config.HookConfig{
		"budget_warning": {{Command: "exit 0"}},
	}); err == nil {
		t.Fatal("RegisterCommandHooks must surface the rejection")
	}
}

func TestNewCommandHooksStillAcceptsFiredEvents(t *testing.T) {
	hs, err := NewCommandHooks(map[string][]config.HookConfig{
		"pre_turn":      {{Command: "exit 0"}},
		"pre_tool_use":  {{Command: "exit 0"}},
		"post_tool_use": {{Command: "exit 0"}},
		"file_change":   {{Command: "exit 0"}},
	})
	if err != nil {
		t.Fatalf("events with real firing points must stay accepted: %v", err)
	}
	if len(hs) != 4 {
		t.Fatalf("expected 4 hooks, got %d", len(hs))
	}
}

func TestSessionEngineBudgetWarningHookPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("an unfired budget_warning command hook must fail construction")
		}
	}()
	NewSessionEngine(SessionEngineConfig{
		Hooks: map[string][]config.HookConfig{"budget_warning": {{Command: "exit 0"}}},
	})
}
