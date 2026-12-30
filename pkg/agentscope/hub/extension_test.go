package hub

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func validManifest() ExtensionManifest {
	return ExtensionManifest{
		Name:    "deploy-kit",
		Version: "1.0.0",
		Commands: []ExtensionCommand{
			{Name: "deploy", Path: "commands/deploy.md", Description: "Run a deploy"},
		},
		Hooks:      []ExtensionHook{{Event: "pre_tool", Path: "hooks/guard.sh"}},
		MCPServers: []ExtensionMCP{{Name: "filesystem", Path: "mcp/fs.json"}},
		Skills:     []ExtensionSkill{{Path: "skills/checklist"}},
	}
}

func TestParseExtensionManifest_Valid(t *testing.T) {
	data, err := json.Marshal(validManifest())
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := ParseExtensionManifest(data)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Name != "deploy-kit" || len(manifest.Commands) != 1 || len(manifest.Skills) != 1 {
		t.Fatalf("unexpected manifest: %+v", manifest)
	}
}

func TestExtensionManifest_ValidationTable(t *testing.T) {
	cases := []struct {
		label  string
		mutate func(*ExtensionManifest)
	}{
		{"missing name", func(m *ExtensionManifest) { m.Name = "" }},
		{"uppercase name", func(m *ExtensionManifest) { m.Name = "DeployKit" }},
		{"leading dot name", func(m *ExtensionManifest) { m.Name = ".hidden" }},
		{"git name", func(m *ExtensionManifest) { m.Name = ".git" }},
		{"trailing dot name", func(m *ExtensionManifest) { m.Name = "kit." }},
		{"reserved stem", func(m *ExtensionManifest) { m.Name = "con.txt" }},
		{"reserved name", func(m *ExtensionManifest) { m.Name = "nul" }},
		{"missing version", func(m *ExtensionManifest) { m.Version = " " }},
		{"no components", func(m *ExtensionManifest) {
			m.Commands, m.Hooks, m.MCPServers, m.Skills = nil, nil, nil, nil
		}},
		{"absolute path", func(m *ExtensionManifest) { m.Commands[0].Path = "/etc/passwd" }},
		{"backslash path", func(m *ExtensionManifest) { m.Commands[0].Path = "commands\\deploy.md" }},
		{"parent traversal", func(m *ExtensionManifest) { m.Commands[0].Path = "commands/../../secret" }},
		{"dot component", func(m *ExtensionManifest) { m.Commands[0].Path = "./commands/deploy.md" }},
		{"git component", func(m *ExtensionManifest) { m.Commands[0].Path = ".git/config" }},
		{"double slash", func(m *ExtensionManifest) { m.Commands[0].Path = "commands//deploy.md" }},
		{"trailing slash", func(m *ExtensionManifest) { m.Commands[0].Path = "commands/" }},
		{"drive path", func(m *ExtensionManifest) { m.Commands[0].Path = "C:/commands/deploy.md" }},
		{"uppercase command name", func(m *ExtensionManifest) { m.Commands[0].Name = "Deploy" }},
		{"duplicate command name", func(m *ExtensionManifest) {
			m.Commands = append(m.Commands, ExtensionCommand{Name: "deploy", Path: "commands/other.md"})
		}},
		{"duplicate command path", func(m *ExtensionManifest) {
			m.Commands = append(m.Commands, ExtensionCommand{Name: "other", Path: "commands/deploy.md"})
		}},
		{"empty hook event", func(m *ExtensionManifest) { m.Hooks[0].Event = " " }},
		{"duplicate hook path", func(m *ExtensionManifest) {
			m.Hooks = append(m.Hooks, ExtensionHook{Event: "post_tool", Path: "hooks/guard.sh"})
		}},
		{"duplicate mcp name", func(m *ExtensionManifest) {
			m.MCPServers = append(m.MCPServers, ExtensionMCP{Name: "filesystem", Path: "mcp/other.json"})
		}},
		{"duplicate mcp path", func(m *ExtensionManifest) {
			m.MCPServers = append(m.MCPServers, ExtensionMCP{Name: "other", Path: "mcp/fs.json"})
		}},
		{"duplicate skill path", func(m *ExtensionManifest) {
			m.Skills = append(m.Skills, ExtensionSkill{Path: "skills/checklist"})
		}},
		{"bad skill path", func(m *ExtensionManifest) { m.Skills[0].Path = "../outside" }},
	}
	for _, testCase := range cases {
		t.Run(testCase.label, func(t *testing.T) {
			manifest := validManifest()
			testCase.mutate(&manifest)
			if err := manifest.Validate(); err == nil {
				t.Fatalf("manifest should be invalid: %+v", manifest)
			}
		})
	}
}

func TestExtensionManifest_NestedSlashPaths(t *testing.T) {
	manifest := validManifest()
	manifest.Commands[0].Path = "commands/nested/deep/deploy.md"
	manifest.Skills[0].Path = "skills/group/checklist"
	if err := manifest.Validate(); err != nil {
		t.Fatalf("nested slash paths must validate on every OS: %v", err)
	}
}

func TestExtensionManifest_NilAndBadJSON(t *testing.T) {
	var nilManifest *ExtensionManifest
	if err := nilManifest.Validate(); err == nil {
		t.Fatal("nil manifest should be invalid")
	}
	if _, err := ParseExtensionManifest([]byte("{not json")); err == nil {
		t.Fatal("bad JSON should error")
	}
	if _, err := ParseExtensionManifest([]byte(`{"name":"x","version":"1"}`)); err == nil {
		t.Fatal("component-less manifest should error")
	}
}

func TestNormalizeExtensionSource_RejectsHostileInput(t *testing.T) {
	hostile := []string{
		"",
		"-dash-leading",
		"--upload-pack=evil",
		"ext::sh -c 'echo pwned'",
		"ssh://git@host/repo",
		"ftp://host/repo",
		"git://host/repo",
		"https://",
		"file://remotehost/path",
		"/nonexistent/path/that/does/not/exist",
	}
	for _, source := range hostile {
		if _, err := normalizeExtensionSource(source); err == nil {
			t.Fatalf("source %q should be rejected", source)
		}
	}
}

func TestValidateExtensionRef(t *testing.T) {
	valid := []string{"", "main", "v1.2.3", "release/2026-01", "feature_x"}
	for _, ref := range valid {
		if err := validateExtensionRef(ref); err != nil {
			t.Fatalf("ref %q should be valid: %v", ref, err)
		}
	}
	invalid := []string{"-x", "--upload-pack=evil", "/leading", "a..b", "x@{y}", "trail.", "x.lock", "bad ref", "semi;colon"}
	for _, ref := range invalid {
		if err := validateExtensionRef(ref); err == nil {
			t.Fatalf("ref %q should be invalid", ref)
		}
	}
}

func TestNormalizeExtensionSource_LocalDirToFileURL(t *testing.T) {
	dir := t.TempDir()
	url, err := normalizeExtensionSource(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(url, "file:///") {
		t.Fatalf("want file:/// URL, got %q", url)
	}
	spaced := t.TempDir() + "/my repo"
	if err := os.MkdirAll(spaced, 0o755); err != nil {
		t.Fatal(err)
	}
	url, err = normalizeExtensionSource(spaced)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(url, "%20") {
		t.Fatalf("spaces should be percent-escaped: %q", url)
	}
}

func TestNormalizeExtensionSource_FileURLCanonicalization(t *testing.T) {
	cases := []struct {
		source string
		want   string
	}{
		{"file://C:/Users/RUNNER~1/AppData/Local/Temp/my repo", "file:///C:/Users/RUNNER~1/AppData/Local/Temp/my%20repo"},
		{"file://c:/ProgramData/my repo", "file:///c:/ProgramData/my%20repo"},
		{"file://C:/Users/RUNNER~1/my%20repo", "file:///C:/Users/RUNNER~1/my%20repo"},
		{"file:///C:/Users/RUNNER~1/my repo", "file:///C:/Users/RUNNER~1/my%20repo"},
		{"file:///tmp/my repo", "file:///tmp/my%20repo"},
		{"file:///tmp/my%20repo", "file:///tmp/my%20repo"},
		{"file:////server/share/my repo", "file:////server/share/my%20repo"},
		{"file://localhost/tmp/my repo", "file://localhost/tmp/my%20repo"},
	}
	for _, testCase := range cases {
		got, err := normalizeExtensionSource(testCase.source)
		if err != nil {
			t.Fatalf("source %q should normalize: %v", testCase.source, err)
		}
		if got != testCase.want {
			t.Fatalf("source %q: got %q, want %q", testCase.source, got, testCase.want)
		}
	}
}

func TestNormalizeExtensionSource_RejectsFileURLTraversal(t *testing.T) {
	hostile := []string{
		"file:///tmp/../etc/repo",
		"file:///tmp/%2e%2e/etc/repo",
		"file:///tmp/..%2fetc/repo",
		"file:///tmp/..\\etc/repo",
		"file://C:/Users/../Windows/repo",
		"file://C:80/path",
		"file://C:",
		"file://user@C:/path",
		"file://127.0.0.1/path",
	}
	for _, source := range hostile {
		if _, err := normalizeExtensionSource(source); err == nil {
			t.Fatalf("source %q should be rejected", source)
		}
	}
}
