package memory

import (
	"context"
	"strings"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/permission"
)

func TestListMemoryTool(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryStore()
	_ = store.Add(ctx, "user likes Go", "u", "a")
	_ = store.Add(ctx, "user prefers tabs", "u", "a")
	_ = store.Add(ctx, "other user secret", "other", "a")

	tl := newListMemoryTool(store, "u")
	resp, err := tl.Execute(ctx, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if resp.State != message.ToolResultSuccess {
		t.Fatalf("list should succeed: %+v", resp)
	}
	text := respText(t, resp)
	if !strings.Contains(text, "user likes Go") || !strings.Contains(text, "user prefers tabs") {
		t.Fatalf("list must show the user's memories, got %q", text)
	}
	if strings.Contains(text, "other user secret") {
		t.Fatalf("list must be scoped to the user, got %q", text)
	}
	if !strings.Contains(text, "(id: mem_1)") {
		t.Fatalf("list must expose IDs, got %q", text)
	}
}

func TestListMemoryToolEmpty(t *testing.T) {
	tl := newListMemoryTool(NewInMemoryStore(), "u")
	resp, err := tl.Execute(context.Background(), map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(respText(t, resp), "no memories stored") {
		t.Fatalf("empty store must say so, got %q", respText(t, resp))
	}
}

func TestListMemoryToolLimit(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryStore()
	for i := 0; i < 5; i++ {
		_ = store.Add(ctx, "fact", "u", "a")
	}
	tl := newListMemoryTool(store, "u")
	resp, err := tl.Execute(ctx, map[string]any{"limit": float64(2)})
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(respText(t, resp), "(id: "); n != 2 {
		t.Fatalf("limit=2 must return 2 entries, got %d", n)
	}
}

func TestListMemoryToolCheckPermissions(t *testing.T) {
	d := newListMemoryTool(NewInMemoryStore(), "u").CheckPermissions(nil, nil)
	if d.Behavior != permission.BehaviorAllow {
		t.Fatalf("list_memory must be auto-allowed, got %v", d.Behavior)
	}
}

func TestMemoryToolLimit(t *testing.T) {
	cases := []struct {
		name string
		v    any
		def  int
		want int
	}{
		{"absent", nil, 50, 50},
		{"non-numeric", "many", 50, 50},
		{"zero", float64(0), 50, 50},
		{"negative", float64(-3), 50, 50},
		{"positive", float64(7), 50, 7},
		{"clamped", float64(1e9), 50, maxMemoryToolLimit},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := memoryToolLimit(tc.v, tc.def); got != tc.want {
				t.Fatalf("memoryToolLimit(%v,%d) = %d, want %d", tc.v, tc.def, got, tc.want)
			}
		})
	}
}
