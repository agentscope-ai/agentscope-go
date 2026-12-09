package model

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// Local $ref pointers must be inlined before Gemini stripping so referenced
// subschemas survive (board #239 item 6, upstream Python #3898).
func TestSanitizeSchemaForGeminiInlinesRefs(t *testing.T) {
	raw := json.RawMessage(`{
		"type":"object",
		"properties":{"addr":{"$ref":"#/$defs/Address"}},
		"$defs":{"Address":{"type":"object","properties":{"city":{"type":"string"}}}}
	}`)
	out := SanitizeSchemaForGemini(raw)
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if strings.Contains(string(out), "$ref") || strings.Contains(string(out), "$defs") {
		t.Fatalf("output still carries $ref/$defs: %s", out)
	}
	addr := m["properties"].(map[string]any)["addr"].(map[string]any)
	if addr["type"] != "object" {
		t.Fatalf("addr type = %v, want object (inlined)", addr["type"])
	}
	city := addr["properties"].(map[string]any)["city"].(map[string]any)
	if city["type"] != "string" {
		t.Fatalf("city type = %v, want string", city["type"])
	}
}

func TestSanitizeSchemaForGeminiInlinesDefinitions(t *testing.T) {
	raw := json.RawMessage(`{"type":"object","properties":{"a":{"$ref":"#/definitions/A"}},"definitions":{"A":{"type":"integer"}}}`)
	out := SanitizeSchemaForGemini(raw)
	var m map[string]any
	_ = json.Unmarshal(out, &m)
	a := m["properties"].(map[string]any)["a"].(map[string]any)
	if a["type"] != "integer" {
		t.Fatalf("a type = %v, want integer", a["type"])
	}
}

func TestSanitizeSchemaForGeminiCyclicRefsTerminate(t *testing.T) {
	raw := json.RawMessage(`{
		"type":"object",
		"properties":{"x":{"$ref":"#/$defs/A"}},
		"$defs":{"A":{"$ref":"#/$defs/B"},"B":{"$ref":"#/$defs/A"}}
	}`)
	out := SanitizeSchemaForGemini(raw)
	if strings.Contains(string(out), "$ref") {
		t.Fatalf("cyclic output still carries $ref: %s", out)
	}
}

func TestSanitizeSchemaForGeminiUnresolvableRefStripped(t *testing.T) {
	raw := json.RawMessage(`{"type":"object","properties":{"y":{"$ref":"#/$defs/Missing"}}}`)
	out := SanitizeSchemaForGemini(raw)
	if strings.Contains(string(out), "$ref") {
		t.Fatalf("unresolvable $ref not stripped: %s", out)
	}
}

// Recursive self-reference (Node.children.items -> Node) must terminate without
// building a cyclic map graph (regression: naive reference-merge stack-overflowed).
func TestSanitizeSchemaForGeminiRecursiveSelfRefTerminates(t *testing.T) {
	raw := json.RawMessage(`{
		"type":"object",
		"properties":{"root":{"$ref":"#/$defs/Node"}},
		"$defs":{"Node":{"type":"object","properties":{"children":{"type":"array","items":{"$ref":"#/$defs/Node"}}}}}
	}`)
	out := SanitizeSchemaForGemini(raw)
	if strings.Contains(string(out), "$ref") || strings.Contains(string(out), "$defs") {
		t.Fatalf("recursive output still carries $ref/$defs: %s", out)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	root := m["properties"].(map[string]any)["root"].(map[string]any)
	if root["type"] != "object" {
		t.Fatalf("root type = %v, want object (inlined once)", root["type"])
	}
}

// Nested A<->B cycle through properties must terminate (cycle left as $ref then stripped).
func TestSanitizeSchemaForGeminiNestedCycleTerminates(t *testing.T) {
	raw := json.RawMessage(`{
		"type":"object",
		"properties":{"x":{"$ref":"#/$defs/A"}},
		"$defs":{
			"A":{"type":"object","properties":{"b":{"$ref":"#/$defs/B"}}},
			"B":{"type":"object","properties":{"a":{"$ref":"#/$defs/A"}}}
		}
	}`)
	out := SanitizeSchemaForGemini(raw)
	if strings.Contains(string(out), "$ref") {
		t.Fatalf("nested cycle output still carries $ref: %s", out)
	}
}

// A $ref chain deeper than the resolution bound must terminate (depth-cap branch).
func TestSanitizeSchemaForGeminiDeepRefChainTerminates(t *testing.T) {
	defs := map[string]any{}
	for i := 0; i < 40; i++ {
		defs[fmt.Sprintf("L%d", i)] = map[string]any{"$ref": fmt.Sprintf("#/$defs/L%d", i+1)}
	}
	defs["L40"] = map[string]any{"type": "string"}
	schema := map[string]any{
		"type":       "object",
		"properties": map[string]any{"x": map[string]any{"$ref": "#/$defs/L0"}},
		"$defs":      defs,
	}
	raw, _ := json.Marshal(schema)
	out := SanitizeSchemaForGemini(raw)
	if strings.Contains(string(out), "$ref") {
		t.Fatalf("deep chain output still carries $ref: %s", out)
	}
}

// Merged targets containing arrays and scalars are deep-copied (copy branches).
func TestSanitizeSchemaForGeminiInlinesArrayTarget(t *testing.T) {
	raw := json.RawMessage(`{
		"type":"object",
		"properties":{"tags":{"$ref":"#/$defs/Tags"}},
		"$defs":{"Tags":{"type":"array","items":{"type":"string"},"minItems":1}}
	}`)
	out := SanitizeSchemaForGemini(raw)
	var m map[string]any
	_ = json.Unmarshal(out, &m)
	tags := m["properties"].(map[string]any)["tags"].(map[string]any)
	if tags["type"] != "array" {
		t.Fatalf("tags type = %v, want array", tags["type"])
	}
	if _, ok := tags["items"].(map[string]any); !ok {
		t.Fatalf("tags items not inlined: %v", tags["items"])
	}
}

// Cover deep-copy of array values, resolution through composition arrays, and
// pointer walks that hit a non-map segment (unresolvable).
func TestSanitizeSchemaForGeminiCopyAndPointerBranches(t *testing.T) {
	raw := json.RawMessage(`{
		"type":"object",
		"properties":{
			"e":{"$ref":"#/$defs/E"},
			"u":{"$ref":"#/$defs/Arr/0"}
		},
		"$defs":{
			"E":{"enum":["a","b"],"anyOf":[{"type":"string"},{"type":"integer"}]},
			"Arr":["not-a-map"]
		}
	}`)
	out := SanitizeSchemaForGemini(raw)
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	e := m["properties"].(map[string]any)["e"].(map[string]any)
	if _, ok := e["enum"].([]any); !ok {
		t.Fatalf("enum array not deep-copied: %v", e["enum"])
	}
	if strings.Contains(string(out), "$ref") {
		t.Fatalf("output still carries $ref: %s", out)
	}
}
