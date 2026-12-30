package skill

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// ClaudePluginManifest is the subset of .claude-plugin/plugin.json used for
// import. Unknown fields are ignored.
type ClaudePluginManifest struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Version     string `json:"version"`
}

// ImportedItem records one successfully imported component.
type ImportedItem struct {
	Kind string // "skill" or "command"
	Name string
	Dir  string
}

// SkippedItem records one component that was not imported, with the reason.
type SkippedItem struct {
	Path   string
	Reason string
}

// ImportReport summarizes a Claude plugin import.
type ImportReport struct {
	Plugin   string
	Imported []ImportedItem
	Skipped  []SkippedItem
}

// CommandDraft converts a Claude-style command markdown file into a skill
// draft. Optional YAML frontmatter supplies the description (other keys such
// as allowed-tools are ignored); the body becomes the instructions. The
// category is "command".
func CommandDraft(name string, data []byte) (*Draft, error) {
	if strings.TrimSpace(name) == "" {
		return nil, fmt.Errorf("%w: command name is required", ErrInvalidInput)
	}
	description := name
	body := strings.TrimSpace(string(data))
	if frontmatter, rest, ok := splitFrontmatter(body); ok {
		var fm struct {
			Description string `yaml:"description"`
		}
		if err := yaml.Unmarshal([]byte(frontmatter), &fm); err != nil {
			return nil, fmt.Errorf("%w: command frontmatter: %v", ErrInvalidInput, err)
		}
		if fm.Description != "" {
			description = fm.Description
		}
		body = strings.TrimSpace(rest)
	}
	if body == "" {
		return nil, fmt.Errorf("%w: command %q has no instructions", ErrInvalidInput, name)
	}
	return &Draft{Name: name, Description: description, Category: "command", Markdown: body}, nil
}

// ImportClaudePlugin imports a Claude-style plugin directory into the store
// partition: skills/*/SKILL.md directories are copied with AddDir (unknown
// frontmatter keys are ignored by the parser), and commands/*.md files are
// converted to skills. Structural failures (missing manifest, unreadable
// plugin, a symlinked .claude-plugin directory) return an error; per-item
// failures are recorded in Skipped.
//
// Symlinked entries (including the commands and skills folders themselves)
// and skill trees containing symlinks or irregular files are skipped, never
// followed. The source directory is caller-owned; checks and copies are not
// atomic against concurrent modification of the source.
func ImportClaudePlugin(store *Store, agentID, pluginDir string) (*ImportReport, error) {
	if store == nil {
		return nil, fmt.Errorf("%w: store is required", ErrInvalidInput)
	}
	// Lstat the manifest directory too: Lstat of plugin.json alone would
	// still follow a symlinked .claude-plugin directory out of the plugin.
	manifestDir := filepath.Join(pluginDir, ".claude-plugin")
	dirInfo, err := os.Lstat(manifestDir)
	if err != nil {
		return nil, fmt.Errorf("skill: read plugin manifest: %w", err)
	}
	if !dirInfo.IsDir() {
		return nil, fmt.Errorf("skill: plugin manifest dir is not a regular directory: %s", manifestDir)
	}
	manifestPath := filepath.Join(manifestDir, "plugin.json")
	info, err := os.Lstat(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("skill: read plugin manifest: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("skill: plugin manifest is not a regular file: %s", manifestPath)
	}
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("skill: read plugin manifest: %w", err)
	}
	var manifest ClaudePluginManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("skill: parse plugin manifest: %w", err)
	}
	if strings.TrimSpace(manifest.Name) == "" {
		return nil, fmt.Errorf("%w: plugin manifest name is required", ErrInvalidInput)
	}

	report := &ImportReport{Plugin: manifest.Name}
	if err := importClaudeSkills(store, agentID, pluginDir, report); err != nil {
		return nil, err
	}
	if err := importClaudeCommands(store, agentID, pluginDir, report); err != nil {
		return nil, err
	}
	return report, nil
}

func importClaudeSkills(store *Store, agentID, pluginDir string, report *ImportReport) error {
	skillsDir := filepath.Join(pluginDir, "skills")
	// Lstat before ReadDir: ReadDir would follow a symlinked skills folder
	// and import content from outside the plugin.
	info, err := os.Lstat(skillsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("skill: read plugin skills dir: %w", err)
	}
	if !info.IsDir() {
		report.Skipped = append(report.Skipped, SkippedItem{Path: "skills", Reason: "not a regular directory"})
		return nil
	}
	entries, err := os.ReadDir(skillsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("skill: read plugin skills dir: %w", err)
	}
	for _, entry := range entries {
		rel := filepath.Join("skills", entry.Name())
		if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			report.Skipped = append(report.Skipped, SkippedItem{Path: rel, Reason: "not a regular directory"})
			continue
		}
		dir := filepath.Join(skillsDir, entry.Name())
		if err := CheckRegularTree(dir); err != nil {
			report.Skipped = append(report.Skipped, SkippedItem{Path: rel, Reason: err.Error()})
			continue
		}
		skillPath := filepath.Join(dir, "SKILL.md")
		skillInfo, err := os.Lstat(skillPath)
		if err != nil || !skillInfo.Mode().IsRegular() {
			report.Skipped = append(report.Skipped, SkippedItem{Path: rel, Reason: "missing regular SKILL.md"})
			continue
		}
		if err := store.AddDir(agentID, dir); err != nil {
			report.Skipped = append(report.Skipped, SkippedItem{Path: rel, Reason: err.Error()})
			continue
		}
		name := entry.Name()
		if sk, err := parseSKILLFile(skillPath, dir); err == nil {
			name = sk.Name
		}
		report.Imported = append(report.Imported, ImportedItem{Kind: "skill", Name: name, Dir: entry.Name()})
	}
	return nil
}

func importClaudeCommands(store *Store, agentID, pluginDir string, report *ImportReport) error {
	commandsDir := filepath.Join(pluginDir, "commands")
	// Lstat before ReadDir: ReadDir would follow a symlinked commands folder
	// and import content from outside the plugin.
	info, err := os.Lstat(commandsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("skill: read plugin commands dir: %w", err)
	}
	if !info.IsDir() {
		report.Skipped = append(report.Skipped, SkippedItem{Path: "commands", Reason: "not a regular directory"})
		return nil
	}
	entries, err := os.ReadDir(commandsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("skill: read plugin commands dir: %w", err)
	}
	for _, entry := range entries {
		rel := filepath.Join("commands", entry.Name())
		if entry.IsDir() || !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".md") {
			report.Skipped = append(report.Skipped, SkippedItem{Path: rel, Reason: "not a regular markdown file"})
			continue
		}
		data, err := os.ReadFile(filepath.Join(commandsDir, entry.Name()))
		if err != nil {
			report.Skipped = append(report.Skipped, SkippedItem{Path: rel, Reason: err.Error()})
			continue
		}
		draft, err := CommandDraft(strings.TrimSuffix(entry.Name(), ".md"), data)
		if err != nil {
			report.Skipped = append(report.Skipped, SkippedItem{Path: rel, Reason: err.Error()})
			continue
		}
		dirName, err := store.Add(agentID, draft.Name, draft.Description, draft.Category, draft.Markdown)
		if err != nil {
			report.Skipped = append(report.Skipped, SkippedItem{Path: rel, Reason: err.Error()})
			continue
		}
		report.Imported = append(report.Imported, ImportedItem{Kind: "command", Name: draft.Name, Dir: dirName})
	}
	return nil
}
