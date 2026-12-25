package tool

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

type captureSpawner struct {
	got  *SpawnConfig
	task string
	err  error
}

func (s *captureSpawner) Spawn(_ context.Context, cfg *SpawnConfig, task string) (*SpawnResult, error) {
	s.got = cfg
	s.task = task
	if s.err != nil {
		return nil, s.err
	}
	return &SpawnResult{Output: "done", TokensIn: 1, TokensOut: 2, Duration: time.Second}, nil
}

func TestSpawnToolParsesConfig(t *testing.T) {
	sp := &captureSpawner{}
	tl := SpawnTool(WithSpawner(sp))
	resp, err := tl.Execute(context.Background(), map[string]any{
		"prompt":        "do the thing",
		"system_prompt": "be terse",
		"max_iters":     float64(7),
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil || resp.State != message.ToolResultSuccess {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if sp.got == nil {
		t.Fatal("spawner not called")
	}
	if sp.got.SystemPrompt != "be terse" || sp.got.MaxIters != 7 {
		t.Fatalf("config not forwarded: %+v", sp.got)
	}
	if sp.task != "do the thing" {
		t.Fatalf("task = %q", sp.task)
	}
}

func TestSpawnToolMaxItersTypes(t *testing.T) {
	cases := []struct {
		name string
		val  any
		want int
	}{
		{"float64", float64(7), 7},
		{"int", 5, 5},
		{"json.Number", json.Number("9"), 9},
		{"negative", float64(-3), 0},
		{"non-numeric", "many", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sp := &captureSpawner{}
			tl := SpawnTool(WithSpawner(sp))
			if _, err := tl.Execute(context.Background(), map[string]any{"prompt": "x", "max_iters": tc.val}); err != nil {
				t.Fatal(err)
			}
			if sp.got.MaxIters != tc.want {
				t.Fatalf("max_iters = %d, want %d", sp.got.MaxIters, tc.want)
			}
		})
	}
}

func TestSpawnToolRequiresPrompt(t *testing.T) {
	tl := SpawnTool(WithSpawner(&captureSpawner{}))
	resp, err := tl.Execute(context.Background(), map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil || resp.State != message.ToolResultError {
		t.Fatalf("missing prompt must error: %+v", resp)
	}
}

func TestSpawnToolDefaults(t *testing.T) {
	sp := &captureSpawner{}
	tl := SpawnTool(WithSpawner(sp))
	if _, err := tl.Execute(context.Background(), map[string]any{"prompt": "x"}); err != nil {
		t.Fatal(err)
	}
	if sp.got.MaxIters != 0 {
		t.Fatalf("omitted max_iters must stay zero: %+v", sp.got)
	}
}

func TestSpawnToolNoSpawner(t *testing.T) {
	resp, err := SpawnTool().Execute(context.Background(), map[string]any{"prompt": "x"})
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil || resp.State != message.ToolResultError {
		t.Fatalf("missing spawner must error: %+v", resp)
	}
}

func TestSpawnToolSpawnerError(t *testing.T) {
	sp := &captureSpawner{err: errors.New("boom")}
	resp, err := SpawnTool(WithSpawner(sp)).Execute(context.Background(), map[string]any{"prompt": "x"})
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil || resp.State != message.ToolResultError {
		t.Fatalf("spawner error must surface: %+v", resp)
	}
}

func TestSpawnToolParsesAgent(t *testing.T) {
	sp := &captureSpawner{}
	tl := SpawnTool(WithSpawner(sp))
	if _, err := tl.Execute(context.Background(), map[string]any{"prompt": "x", "agent": "reviewer"}); err != nil {
		t.Fatal(err)
	}
	if sp.got.Agent != "reviewer" {
		t.Fatalf("agent name not forwarded: %+v", sp.got)
	}
}
