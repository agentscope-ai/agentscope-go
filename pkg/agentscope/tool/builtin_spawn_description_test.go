package tool

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestSpawnToolDescriptionDocumentsToolDefaults checks the Agent tool tells
// the model a child gets no tools unless names are passed and where the
// valid names come from.
func TestSpawnToolDescriptionDocumentsToolDefaults(t *testing.T) {
	tl := SpawnTool()
	desc := tl.Description()
	if !strings.Contains(desc, "no tools") {
		t.Fatalf("description must say the child gets no tools by default: %q", desc)
	}
	if !strings.Contains(desc, "registry") {
		t.Fatalf("description must point at the host registry for tool names: %q", desc)
	}
	var schema struct {
		Properties struct {
			Tools struct {
				Description string `json:"description"`
			} `json:"tools"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(tl.InputSchema(), &schema); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(schema.Properties.Tools.Description, "no tools") {
		t.Fatalf("tools schema description must say the child gets no tools unless names are passed: %q", schema.Properties.Tools.Description)
	}
}
