package runtime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/config"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/loop"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
)

func TestSessionEngineAutoRegistersHooks(t *testing.T) {
	skipWithoutPOSIXShell(t)
	marker := filepath.Join(t.TempDir(), "post_turn")
	mc := &seMockModelCaller{
		resp: &model.ChatResponse{
			Content: []message.ContentBlock{message.TextBlock{Type: "text", Text: "ok"}},
			IsLast:  true,
		},
	}
	se := NewSessionEngine(SessionEngineConfig{
		LoopOptions: []loop.Option{loop.WithModelCaller(mc), loop.WithMaxIters(1)},
		Hooks: map[string][]config.HookConfig{
			"post_turn": {{Command: "touch '" + marker + "'", Timeout: 5}},
		},
	})
	if se.Hooks().HookCount() != 1 {
		t.Fatalf("HookCount = %d, want 1 auto-registered command hook", se.Hooks().HookCount())
	}
	for range se.SubmitMessage(context.Background(), "test") {
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("configured post_turn hook must run during a real turn: %v", err)
	}
}

func TestSessionEngineAutoRegisterUnknownEventPanics(t *testing.T) {
	defer func() {
		recovered := recover()
		if recovered == nil {
			t.Fatal("unknown hook event must panic per the construction contract")
		}
		if msg, ok := recovered.(string); !ok || !strings.Contains(msg, "hook") {
			t.Fatalf("panic must explain the hook configuration error, got %v", recovered)
		}
	}()
	NewSessionEngine(SessionEngineConfig{
		Hooks: map[string][]config.HookConfig{"not_an_event": {{Command: "exit 0"}}},
	})
}

func TestSessionEngineAutoRegisterEmptyCommandPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("empty hook command must panic per the construction contract")
		}
	}()
	NewSessionEngine(SessionEngineConfig{
		Hooks: map[string][]config.HookConfig{"pre_turn": {{Command: "  "}}},
	})
}

func TestSessionEngineWithoutHooksUnchanged(t *testing.T) {
	se := NewSessionEngine(SessionEngineConfig{})
	if se.Hooks().HookCount() != 0 {
		t.Fatalf("HookCount = %d, want 0 without configured hooks", se.Hooks().HookCount())
	}
}
