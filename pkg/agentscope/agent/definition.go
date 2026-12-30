package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// AgentDefinition is a serializable preset for a spawned subagent (RFC #315
// A2). It captures the JSON-safe parts of SpawnConfig — a persona prompt and an
// iteration budget — so a host can predefine subagents and spawn them by name.
// Model and Tools are runtime instances, not part of a definition; the subagent
// inherits the parent's model and has no tools unless the spawn arguments pass
// tools.
type AgentDefinition struct {
	Name         string `json:"name"`
	Description  string `json:"description,omitempty"`
	SystemPrompt string `json:"system_prompt,omitempty"`
	MaxIters     int    `json:"max_iters,omitempty"`
}

// Validate checks the definition has a non-empty name and a non-negative
// iteration budget.
func (d AgentDefinition) Validate() error {
	if strings.TrimSpace(d.Name) == "" {
		return fmt.Errorf("agent definition: name is required")
	}
	if d.MaxIters < 0 {
		return fmt.Errorf("agent definition %q: max_iters must be >= 0", d.Name)
	}
	return nil
}

// LoadAgentDefinitions reads *.json agent definitions from dir, one
// AgentDefinition object per file, validating each. A missing directory returns
// no definitions (hosts may point at an optional directory); a malformed or
// invalid definition is an error.
func LoadAgentDefinitions(dir string) ([]AgentDefinition, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("agent definitions: read dir: %w", err)
	}
	var defs []AgentDefinition
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("agent definitions: read %s: %w", path, err)
		}
		var d AgentDefinition
		if err := json.Unmarshal(data, &d); err != nil {
			return nil, fmt.Errorf("agent definitions: parse %s: %w", path, err)
		}
		if err := d.Validate(); err != nil {
			return nil, fmt.Errorf("agent definitions: %s: %w", path, err)
		}
		defs = append(defs, d)
	}
	return defs, nil
}

// AgentDefinitionsByName indexes definitions by name for AgentSpawner.Definitions.
func AgentDefinitionsByName(defs []AgentDefinition) map[string]AgentDefinition {
	m := make(map[string]AgentDefinition, len(defs))
	for _, d := range defs {
		m[d.Name] = d
	}
	return m
}
