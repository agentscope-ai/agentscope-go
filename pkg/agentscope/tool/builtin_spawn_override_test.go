package tool

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

func TestSpawnToolParsesModelAndTools(t *testing.T) {
	sp := &captureSpawner{}
	tl := SpawnTool(WithSpawner(sp))
	resp, err := tl.Execute(context.Background(), map[string]any{
		"prompt": "do the thing",
		"model":  "fast",
		"tools":  []any{"read", "grep"},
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
	if sp.got.Model != "fast" {
		t.Fatalf("model = %q, want fast", sp.got.Model)
	}
	if !reflect.DeepEqual(sp.got.Tools, []string{"read", "grep"}) {
		t.Fatalf("tools = %v, want [read grep]", sp.got.Tools)
	}
}

func TestSpawnToolToolsStringSlice(t *testing.T) {
	sp := &captureSpawner{}
	tl := SpawnTool(WithSpawner(sp))
	if _, err := tl.Execute(context.Background(), map[string]any{
		"prompt": "x",
		"tools":  []string{"read"},
	}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(sp.got.Tools, []string{"read"}) {
		t.Fatalf("tools = %v, want [read]", sp.got.Tools)
	}
}

func TestSpawnToolToolsRejectsNonStringElement(t *testing.T) {
	sp := &captureSpawner{}
	resp, err := SpawnTool(WithSpawner(sp)).Execute(context.Background(), map[string]any{
		"prompt": "x",
		"tools":  []any{"read", 3},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil || resp.State != message.ToolResultError {
		t.Fatalf("a non-string tool element must error: %+v", resp)
	}
	if sp.got != nil {
		t.Fatal("spawner must not be called with invalid tools")
	}
}

func TestSpawnToolToolsRejectsNonArray(t *testing.T) {
	sp := &captureSpawner{}
	resp, err := SpawnTool(WithSpawner(sp)).Execute(context.Background(), map[string]any{
		"prompt": "x",
		"tools":  "read",
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil || resp.State != message.ToolResultError {
		t.Fatalf("a non-array tools value must error: %+v", resp)
	}
	if sp.got != nil {
		t.Fatal("spawner must not be called with invalid tools")
	}
}

func TestSpawnToolToolsNullIgnored(t *testing.T) {
	sp := &captureSpawner{}
	resp, err := SpawnTool(WithSpawner(sp)).Execute(context.Background(), map[string]any{
		"prompt": "x",
		"tools":  nil,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil || resp.State != message.ToolResultSuccess {
		t.Fatalf("null tools must be treated as omitted: %+v", resp)
	}
	if len(sp.got.Tools) != 0 {
		t.Fatalf("tools = %v, want empty", sp.got.Tools)
	}
}

func TestSpawnToolModelNonStringIgnored(t *testing.T) {
	sp := &captureSpawner{}
	if _, err := SpawnTool(WithSpawner(sp)).Execute(context.Background(), map[string]any{
		"prompt": "x",
		"model":  42,
	}); err != nil {
		t.Fatal(err)
	}
	if sp.got.Model != "" {
		t.Fatalf("model = %q, want empty for a non-string value", sp.got.Model)
	}
}

func TestSpawnToolOverridesOmitted(t *testing.T) {
	sp := &captureSpawner{}
	if _, err := SpawnTool(WithSpawner(sp)).Execute(context.Background(), map[string]any{"prompt": "x"}); err != nil {
		t.Fatal(err)
	}
	if sp.got.Model != "" || sp.got.Tools != nil {
		t.Fatalf("omitted overrides must stay zero: %+v", sp.got)
	}
}

func TestSpawnToolSchemaDeclaresOverrides(t *testing.T) {
	var schema struct {
		Properties map[string]struct {
			Type  string `json:"type"`
			Items *struct {
				Type string `json:"type"`
			} `json:"items"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(spawnSchema, &schema); err != nil {
		t.Fatal(err)
	}
	modelProp, ok := schema.Properties["model"]
	if !ok || modelProp.Type != "string" {
		t.Fatalf("model property missing or not a string: %+v", modelProp)
	}
	toolsProp, ok := schema.Properties["tools"]
	if !ok || toolsProp.Type != "array" {
		t.Fatalf("tools property missing or not an array: %+v", toolsProp)
	}
	if toolsProp.Items == nil || toolsProp.Items.Type != "string" {
		t.Fatalf("tools items must be strings: %+v", toolsProp.Items)
	}
}
