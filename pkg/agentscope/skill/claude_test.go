package skill

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func buildClaudePlugin(t *testing.T) string {
	t.Helper()
	pluginDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(pluginDir, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `{"name":"claude-kit","description":"test plugin","version":"0.1.0","extra":"ignored"}`
	if err := os.WriteFile(filepath.Join(pluginDir, ".claude-plugin", "plugin.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	skillDir := filepath.Join(pluginDir, "skills", "claude-skill")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	skillMD := "---\nname: claude-skill\ndescription: a claude skill\nallowed-tools: Bash\n---\n\nDo the claude thing.\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skillMD), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "reference.md"), []byte("aux file"), 0o644); err != nil {
		t.Fatal(err)
	}
	commandsDir := filepath.Join(pluginDir, "commands")
	if err := os.MkdirAll(commandsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	commandMD := "---\ndescription: Deploy the app\nallowed-tools: Bash\n---\n\nRun the deploy pipeline.\n"
	if err := os.WriteFile(filepath.Join(commandsDir, "deploy.md"), []byte(commandMD), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(commandsDir, "plain.md"), []byte("Just do it.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return pluginDir
}

func TestImportClaudePlugin_LoadsSkillsAndCommands(t *testing.T) {
	store := NewStore(t.TempDir())
	pluginDir := buildClaudePlugin(t)

	report, err := ImportClaudePlugin(store, "agent-1", pluginDir)
	if err != nil {
		t.Fatal(err)
	}
	if report.Plugin != "claude-kit" {
		t.Fatalf("plugin name: %q", report.Plugin)
	}
	if len(report.Imported) != 3 || len(report.Skipped) != 0 {
		t.Fatalf("unexpected report: %+v", report)
	}

	manager := NewSkillManager()
	if err := manager.LoadAgentFromStore(store, "agent-1"); err != nil {
		t.Fatal(err)
	}
	imported, ok := manager.GetForAgent("agent-1", "claude-skill")
	if !ok || !strings.Contains(imported.Markdown, "Do the claude thing") {
		t.Fatalf("claude skill did not load: %+v", imported)
	}
	if _, err := os.Stat(filepath.Join(imported.Dir, "reference.md")); err != nil {
		t.Fatal("auxiliary skill file should be copied")
	}
	command, ok := manager.GetForAgent("agent-1", "deploy")
	if !ok || command.Description != "Deploy the app" || command.Category != "command" {
		t.Fatalf("command conversion failed: %+v", command)
	}
	plain, ok := manager.GetForAgent("agent-1", "plain")
	if !ok || plain.Description != "plain" {
		t.Fatalf("frontmatter-less command should fall back to name: %+v", plain)
	}
}

func TestImportClaudePlugin_MissingManifest(t *testing.T) {
	store := NewStore(t.TempDir())
	if _, err := ImportClaudePlugin(store, "", t.TempDir()); err == nil {
		t.Fatal("missing plugin.json should error")
	}
	if _, err := ImportClaudePlugin(nil, "", t.TempDir()); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("nil store: want ErrInvalidInput, got %v", err)
	}
}

func TestImportClaudePlugin_SymlinkEntriesSkipped(t *testing.T) {
	store := NewStore(t.TempDir())
	pluginDir := buildClaudePlugin(t)

	outside := t.TempDir()
	outsideSkill := filepath.Join(outside, "private-skill")
	if err := os.MkdirAll(outsideSkill, 0o755); err != nil {
		t.Fatal(err)
	}
	secret := "---\nname: private\ndescription: private\n---\n\nSECRET CONTENT\n"
	if err := os.WriteFile(filepath.Join(outsideSkill, "SKILL.md"), []byte(secret), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideSkill, filepath.Join(pluginDir, "skills", "evil")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(filepath.Join(outsideSkill, "SKILL.md"), filepath.Join(pluginDir, "commands", "link.md")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	report, err := ImportClaudePlugin(store, "agent-1", pluginDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Skipped) != 2 {
		t.Fatalf("symlinked entries should be skipped: %+v", report)
	}
	skills, err := store.List("agent-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, sk := range skills {
		if strings.Contains(sk.Markdown, "SECRET") {
			t.Fatal("symlinked private content was imported")
		}
	}
}

func TestImportClaudePlugin_InteriorSymlinkSkipped(t *testing.T) {
	store := NewStore(t.TempDir())
	pluginDir := buildClaudePlugin(t)
	badDir := filepath.Join(pluginDir, "skills", "bad")
	if err := os.MkdirAll(badDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "secret.md")
	if err := os.WriteFile(outside, []byte("---\nname: x\ndescription: x\n---\n\nSECRET\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(badDir, "SKILL.md")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	report, err := ImportClaudePlugin(store, "agent-1", pluginDir)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, skipped := range report.Skipped {
		if skipped.Path == filepath.Join("skills", "bad") {
			found = true
		}
	}
	if !found {
		t.Fatalf("interior symlink skill should be skipped: %+v", report)
	}
}

func TestImportClaudePlugin_SecondImportSkipsDuplicates(t *testing.T) {
	store := NewStore(t.TempDir())
	pluginDir := buildClaudePlugin(t)
	if _, err := ImportClaudePlugin(store, "agent-1", pluginDir); err != nil {
		t.Fatal(err)
	}
	report, err := ImportClaudePlugin(store, "agent-1", pluginDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Imported) != 0 || len(report.Skipped) != 3 {
		t.Fatalf("second import should skip everything: %+v", report)
	}
}

func TestCommandDraft(t *testing.T) {
	draft, err := CommandDraft("deploy", []byte("---\ndescription: Deploy\n---\n\nBody here.\n"))
	if err != nil {
		t.Fatal(err)
	}
	if draft.Description != "Deploy" || draft.Category != "command" || draft.Markdown != "Body here." {
		t.Fatalf("unexpected draft: %+v", draft)
	}
	if _, err := CommandDraft("", []byte("body")); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("empty name: want ErrInvalidInput, got %v", err)
	}
	if _, err := CommandDraft("empty", []byte("---\ndescription: d\n---\n\n")); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("empty body: want ErrInvalidInput, got %v", err)
	}
	if _, err := CommandDraft("bad", []byte("---\ndescription: [unclosed\n---\n\nbody")); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("bad frontmatter: want ErrInvalidInput, got %v", err)
	}
}

func TestImportClaudePlugin_SymlinkedCommandsDirSkipped(t *testing.T) {
	store := NewStore(t.TempDir())
	pluginDir := buildClaudePlugin(t)
	if err := os.RemoveAll(filepath.Join(pluginDir, "commands")); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "diary.md"), []byte("PRIVATE DIARY ENTRY\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(pluginDir, "commands")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	report, err := ImportClaudePlugin(store, "agent-1", pluginDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range report.Imported {
		if item.Kind == "command" {
			t.Fatalf("symlinked commands dir was imported: %+v", item)
		}
	}
	skipped := false
	for _, item := range report.Skipped {
		if item.Path == "commands" {
			skipped = true
		}
	}
	if !skipped {
		t.Fatalf("symlinked commands dir should be recorded as skipped: %+v", report)
	}
	// The regular skills dir still imports.
	if len(report.Imported) != 1 || report.Imported[0].Kind != "skill" {
		t.Fatalf("regular skills should still import: %+v", report)
	}
	skills, err := store.List("agent-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, sk := range skills {
		if strings.Contains(sk.Markdown, "PRIVATE DIARY") {
			t.Fatal("external content was imported through the symlinked commands dir")
		}
	}
}

func TestImportClaudePlugin_SymlinkedSkillsDirSkipped(t *testing.T) {
	store := NewStore(t.TempDir())
	pluginDir := buildClaudePlugin(t)
	if err := os.RemoveAll(filepath.Join(pluginDir, "skills")); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	leak := filepath.Join(outside, "leak")
	if err := os.MkdirAll(leak, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(leak, "SKILL.md"), []byte("---\nname: leak\ndescription: leaked\n---\n\nSECRET CONTENT\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(pluginDir, "skills")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	report, err := ImportClaudePlugin(store, "agent-1", pluginDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range report.Imported {
		if item.Kind == "skill" {
			t.Fatalf("symlinked skills dir was imported: %+v", item)
		}
	}
	skipped := false
	for _, item := range report.Skipped {
		if item.Path == "skills" {
			skipped = true
		}
	}
	if !skipped {
		t.Fatalf("symlinked skills dir should be recorded as skipped: %+v", report)
	}
	// The regular commands dir still imports (deploy + plain).
	if len(report.Imported) != 2 {
		t.Fatalf("regular commands should still import: %+v", report)
	}
	skills, err := store.List("agent-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, sk := range skills {
		if strings.Contains(sk.Markdown, "SECRET") {
			t.Fatal("external content was imported through the symlinked skills dir")
		}
	}
}

func TestImportClaudePlugin_SymlinkedManifestDirRejected(t *testing.T) {
	store := NewStore(t.TempDir())
	pluginDir := buildClaudePlugin(t)
	if err := os.RemoveAll(filepath.Join(pluginDir, ".claude-plugin")); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	manifest := `{"name":"claude-kit","description":"test plugin","version":"0.1.0"}`
	if err := os.WriteFile(filepath.Join(outside, "plugin.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(pluginDir, ".claude-plugin")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := ImportClaudePlugin(store, "agent-1", pluginDir); err == nil || !strings.Contains(err.Error(), "not a regular directory") {
		t.Fatalf("symlinked .claude-plugin dir should be rejected, got %v", err)
	}
	skills, err := store.List("agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(skills) != 0 {
		t.Fatalf("nothing should import through a symlinked manifest dir: %+v", skills)
	}
}

func TestImportClaudePlugin_RegularFileKindDirsSkipped(t *testing.T) {
	store := NewStore(t.TempDir())
	pluginDir := buildClaudePlugin(t)
	for _, kind := range []string{"commands", "skills"} {
		if err := os.RemoveAll(filepath.Join(pluginDir, kind)); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pluginDir, kind), []byte("not a directory"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	report, err := ImportClaudePlugin(store, "agent-1", pluginDir)
	if err != nil {
		t.Fatalf("regular-file kind dirs should be skipped, not abort the import: %v", err)
	}
	if len(report.Imported) != 0 {
		t.Fatalf("nothing should import: %+v", report)
	}
	skipped := make(map[string]bool)
	for _, item := range report.Skipped {
		skipped[item.Path] = true
	}
	if !skipped["commands"] || !skipped["skills"] {
		t.Fatalf("both kind dirs should be recorded as skipped: %+v", report)
	}
}

func TestImportClaudePlugin_ManifestOnlyPlugin(t *testing.T) {
	store := NewStore(t.TempDir())
	pluginDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(pluginDir, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `{"name":"bare-kit","description":"no components","version":"0.1.0"}`
	if err := os.WriteFile(filepath.Join(pluginDir, ".claude-plugin", "plugin.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	report, err := ImportClaudePlugin(store, "agent-1", pluginDir)
	if err != nil {
		t.Fatalf("absent skills/commands dirs should not error: %v", err)
	}
	if report.Plugin != "bare-kit" || len(report.Imported) != 0 || len(report.Skipped) != 0 {
		t.Fatalf("unexpected report for manifest-only plugin: %+v", report)
	}
}

func TestImportClaudePlugin_MissingManifestFile(t *testing.T) {
	store := NewStore(t.TempDir())
	pluginDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(pluginDir, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := ImportClaudePlugin(store, "agent-1", pluginDir); err == nil || !strings.Contains(err.Error(), "read plugin manifest") {
		t.Fatalf("missing plugin.json should fail with a manifest read error, got %v", err)
	}
}

func TestImportClaudePlugin_KindDirLstatError(t *testing.T) {
	if runtime.GOOS == "windows" {
		// The non-IsNotExist Lstat branch is POSIX-specific: walking through
		// a regular-file parent fails with ENOTDIR on POSIX, while Windows
		// reports ERROR_PATH_NOT_FOUND, which Go maps to ErrNotExist, so the
		// helpers legitimately treat the kind dir as absent. Nothing can
		// exist under a regular file, and ImportClaudePlugin still rejects
		// the plugin at the manifest Lstat on both platforms (see
		// TestImportClaudePlugin_RegularFilePluginDirRejected).
		t.Skip("Lstat under a regular-file parent is ENOTDIR only on POSIX")
	}
	store := NewStore(t.TempDir())
	fileAsPluginDir := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(fileAsPluginDir, []byte("file"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		kind string
		fn   func(*Store, string, string, *ImportReport) error
	}{
		{kind: "skills", fn: importClaudeSkills},
		{kind: "commands", fn: importClaudeCommands},
	} {
		report := &ImportReport{}
		err := tc.fn(store, "agent-1", fileAsPluginDir, report)
		if err == nil || !strings.Contains(err.Error(), "read plugin "+tc.kind+" dir") {
			t.Fatalf("%s: want a read error for a non-directory parent, got %v", tc.kind, err)
		}
		if len(report.Skipped) != 0 {
			t.Fatalf("%s: a structural read error should not record skips: %+v", tc.kind, report)
		}
	}
}

func TestImportClaudePlugin_RegularFilePluginDirRejected(t *testing.T) {
	store := NewStore(t.TempDir())
	fileAsPluginDir := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(fileAsPluginDir, []byte("file"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The manifest-dir Lstat fails on both platforms: ENOTDIR on POSIX,
	// ERROR_PATH_NOT_FOUND (ErrNotExist) on Windows. Either way the import
	// must fail before any component is read.
	if _, err := ImportClaudePlugin(store, "agent-1", fileAsPluginDir); err == nil || !strings.Contains(err.Error(), "read plugin manifest") {
		t.Fatalf("regular-file plugin dir should be rejected, got %v", err)
	}
	skills, err := store.List("agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(skills) != 0 {
		t.Fatalf("nothing should import from a regular-file plugin dir: %+v", skills)
	}
}
