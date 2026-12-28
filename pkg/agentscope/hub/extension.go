package hub

import (
	"encoding/json"
	"fmt"
	"path"
	"strings"
)

// ExtensionManifestName is the manifest file at an extension repository's root.
const ExtensionManifestName = "extension.json"

// ExtensionCommand declares a command document bundled by an extension.
type ExtensionCommand struct {
	Name        string `json:"name"`
	Path        string `json:"path"`
	Description string `json:"description,omitempty"`
}

// ExtensionHook declares a hook file bundled by an extension. The installer
// copies hook files; executing them is the host's responsibility.
type ExtensionHook struct {
	Event string `json:"event"`
	Path  string `json:"path"`
}

// ExtensionMCP declares an MCP server config file bundled by an extension.
type ExtensionMCP struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// ExtensionSkill declares a skill directory (containing SKILL.md) bundled by
// an extension.
type ExtensionSkill struct {
	Path string `json:"path"`
}

// ExtensionManifest bundles commands, hooks, MCP server configs and skills
// into one installable extension. See docs/design/extension-system.md.
type ExtensionManifest struct {
	Name        string             `json:"name"`
	Version     string             `json:"version"`
	Description string             `json:"description,omitempty"`
	Commands    []ExtensionCommand `json:"commands,omitempty"`
	Hooks       []ExtensionHook    `json:"hooks,omitempty"`
	MCPServers  []ExtensionMCP     `json:"mcp_servers,omitempty"`
	Skills      []ExtensionSkill   `json:"skills,omitempty"`
}

// ParseExtensionManifest decodes and validates a manifest document.
func ParseExtensionManifest(data []byte) (*ExtensionManifest, error) {
	var manifest ExtensionManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("hub: parse extension manifest: %w", err)
	}
	if err := manifest.Validate(); err != nil {
		return nil, err
	}
	return &manifest, nil
}

// Validate checks names, paths and uniqueness. Paths use slash semantics on
// every host OS; conversion to native separators happens only at filesystem
// join time.
func (m *ExtensionManifest) Validate() error {
	if m == nil {
		return fmt.Errorf("hub: nil extension manifest")
	}
	if !validExtensionName(m.Name) {
		return fmt.Errorf("hub: invalid extension name %q", m.Name)
	}
	if strings.TrimSpace(m.Version) == "" {
		return fmt.Errorf("hub: extension version is required")
	}
	if len(m.Commands)+len(m.Hooks)+len(m.MCPServers)+len(m.Skills) == 0 {
		return fmt.Errorf("hub: extension manifest declares no components")
	}

	commandNames := make(map[string]bool, len(m.Commands))
	commandPaths := make(map[string]bool, len(m.Commands))
	for _, command := range m.Commands {
		if !validExtensionName(command.Name) {
			return fmt.Errorf("hub: invalid command name %q", command.Name)
		}
		if commandNames[command.Name] {
			return fmt.Errorf("hub: duplicate command name %q", command.Name)
		}
		commandNames[command.Name] = true
		if !validManifestPath(command.Path) {
			return fmt.Errorf("hub: invalid command path %q", command.Path)
		}
		if commandPaths[command.Path] {
			return fmt.Errorf("hub: duplicate command path %q", command.Path)
		}
		commandPaths[command.Path] = true
	}

	hookPaths := make(map[string]bool, len(m.Hooks))
	for _, hook := range m.Hooks {
		if strings.TrimSpace(hook.Event) == "" {
			return fmt.Errorf("hub: hook event is required")
		}
		if !validManifestPath(hook.Path) {
			return fmt.Errorf("hub: invalid hook path %q", hook.Path)
		}
		if hookPaths[hook.Path] {
			return fmt.Errorf("hub: duplicate hook path %q", hook.Path)
		}
		hookPaths[hook.Path] = true
	}

	mcpNames := make(map[string]bool, len(m.MCPServers))
	mcpPaths := make(map[string]bool, len(m.MCPServers))
	for _, server := range m.MCPServers {
		if !validExtensionName(server.Name) {
			return fmt.Errorf("hub: invalid mcp server name %q", server.Name)
		}
		if mcpNames[server.Name] {
			return fmt.Errorf("hub: duplicate mcp server name %q", server.Name)
		}
		mcpNames[server.Name] = true
		if !validManifestPath(server.Path) {
			return fmt.Errorf("hub: invalid mcp path %q", server.Path)
		}
		if mcpPaths[server.Path] {
			return fmt.Errorf("hub: duplicate mcp path %q", server.Path)
		}
		mcpPaths[server.Path] = true
	}

	skillPaths := make(map[string]bool, len(m.Skills))
	for _, entry := range m.Skills {
		if !validManifestPath(entry.Path) {
			return fmt.Errorf("hub: invalid skill path %q", entry.Path)
		}
		if skillPaths[entry.Path] {
			return fmt.Errorf("hub: duplicate skill path %q", entry.Path)
		}
		skillPaths[entry.Path] = true
	}
	return nil
}

// validExtensionName accepts lowercase slugs safe as directory names on
// Linux, macOS and Windows: no leading dot, no trailing dot, no reserved
// device stem (checked before the first dot, so "con.txt" is rejected too).
func validExtensionName(name string) bool {
	if name == "" || name == ".git" || strings.HasSuffix(name, ".") {
		return false
	}
	first := name[0]
	if !(first >= 'a' && first <= 'z' || first >= '0' && first <= '9') {
		return false
	}
	for _, char := range name {
		switch {
		case char >= 'a' && char <= 'z', char >= '0' && char <= '9',
			char == '-', char == '_', char == '.':
		default:
			return false
		}
	}
	stem := name
	if index := strings.IndexByte(name, '.'); index >= 0 {
		stem = name[:index]
	}
	switch strings.ToUpper(stem) {
	case "CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return false
	}
	return true
}

// validManifestPath accepts repository-relative slash paths only. Backslash
// is rejected on every OS (a separator on Windows, a literal byte on Linux);
// drive/UNC forms, absolute paths and ".", "..", ".git" components are out.
func validManifestPath(rel string) bool {
	if rel == "" || strings.Contains(rel, "\\") || strings.HasPrefix(rel, "/") {
		return false
	}
	if strings.Contains(rel, ":") {
		return false
	}
	if path.Clean(rel) != rel {
		return false
	}
	for _, component := range strings.Split(rel, "/") {
		if component == "" || component == "." || component == ".." || component == ".git" {
			return false
		}
	}
	return true
}
