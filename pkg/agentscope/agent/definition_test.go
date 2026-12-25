package agent

import (
	"os"
	"path/filepath"
	"testing"
)

func writeDef(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLoadAgentDefinitions(t *testing.T) {
	dir := t.TempDir()
	writeDef(t, dir, "reviewer.json", `{"name":"reviewer","description":"code review","system_prompt":"be terse","max_iters":5}`)
	writeDef(t, dir, "researcher.json", `{"name":"researcher","system_prompt":"dig deep"}`)
	writeDef(t, dir, "notes.txt", "ignored")

	defs, err := LoadAgentDefinitions(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(defs) != 2 {
		t.Fatalf("expected 2 definitions, got %d", len(defs))
	}
	byName := AgentDefinitionsByName(defs)
	r, ok := byName["reviewer"]
	if !ok || r.SystemPrompt != "be terse" || r.MaxIters != 5 || r.Description != "code review" {
		t.Fatalf("reviewer not parsed: %+v", r)
	}
}

func TestLoadAgentDefinitionsMissingDir(t *testing.T) {
	defs, err := LoadAgentDefinitions(filepath.Join(t.TempDir(), "does-not-exist"))
	if err != nil {
		t.Fatalf("missing dir must be empty, not error: %v", err)
	}
	if len(defs) != 0 {
		t.Fatalf("expected no definitions, got %d", len(defs))
	}
}

func TestLoadAgentDefinitionsInvalid(t *testing.T) {
	cases := map[string]string{
		"bad.json":      `{not json`,
		"noname.json":   `{"system_prompt":"x"}`,
		"negative.json": `{"name":"x","max_iters":-1}`,
	}
	for file, content := range cases {
		t.Run(file, func(t *testing.T) {
			dir := t.TempDir()
			writeDef(t, dir, file, content)
			if _, err := LoadAgentDefinitions(dir); err == nil {
				t.Fatalf("%s must error", content)
			}
		})
	}
}

func TestAgentDefinitionValidate(t *testing.T) {
	if err := (AgentDefinition{Name: "ok"}).Validate(); err != nil {
		t.Fatal(err)
	}
	if err := (AgentDefinition{Name: "  "}).Validate(); err == nil {
		t.Fatal("blank name must error")
	}
	if err := (AgentDefinition{Name: "x", MaxIters: -2}).Validate(); err == nil {
		t.Fatal("negative max_iters must error")
	}
}
