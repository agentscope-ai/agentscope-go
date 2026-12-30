package hub

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/skill"
)

func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_CONFIG_SYSTEM="+os.DevNull,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ALLOW_PROTOCOL=https:file",
	)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, output)
	}
}

func initGitRepo(t *testing.T, dir string) {
	t.Helper()
	runGit(t, dir, "init", "-q")
	runGit(t, dir, "config", "user.email", "test@example.com")
	runGit(t, dir, "config", "user.name", "Test")
}

func commitAll(t *testing.T, dir, message string) {
	t.Helper()
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-qm", message)
}

func writeExtensionFiles(t *testing.T, dir, name, version, skillDirName string) {
	t.Helper()
	manifest := ExtensionManifest{
		Name:    name,
		Version: version,
		Commands: []ExtensionCommand{
			{Name: "deploy", Path: "commands/deploy.md", Description: "Run a deploy"},
		},
		Hooks:      []ExtensionHook{{Event: "pre_tool", Path: "hooks/guard.sh"}},
		MCPServers: []ExtensionMCP{{Name: "filesystem", Path: "mcp/fs.json"}},
		Skills:     []ExtensionSkill{{Path: "skills/" + skillDirName}},
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		ExtensionManifestName:                  string(data),
		"commands/deploy.md":                   "# Deploy\n\nRun the pipeline.\n",
		"hooks/guard.sh":                       "#!/bin/sh\necho guard\n",
		"mcp/fs.json":                          `{"command":"echo","args":["hi"]}`,
		"skills/" + skillDirName + "/SKILL.md": "---\nname: checklist-skill\ndescription: checklist\n---\n\nCheck the list. " + version + "\n",
	}
	for rel, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func buildExtensionRepo(t *testing.T, name, version string) string {
	t.Helper()
	dir := t.TempDir()
	initGitRepo(t, dir)
	writeExtensionFiles(t, dir, name, version, "checklist")
	commitAll(t, dir, "version "+version)
	return dir
}

func newTestInstaller(t *testing.T, withStore bool) (*ExtensionInstaller, *skill.Store) {
	t.Helper()
	installer, err := NewExtensionInstaller(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var store *skill.Store
	if withStore {
		store = skill.NewStore(t.TempDir())
		installer.Skills = store
		installer.AgentID = "agent-1"
	}
	return installer, store
}

func TestExtensionInstall_BundlesAllKinds(t *testing.T) {
	requireGit(t)
	installer, store := newTestInstaller(t, true)
	repo := buildExtensionRepo(t, "test-ext", "1.0.0")

	record, err := installer.Install(context.Background(), repo, "")
	if err != nil {
		t.Fatal(err)
	}
	if record.Manifest.Version != "1.0.0" || record.Commit == "" || record.Source != repo {
		t.Fatalf("unexpected record: %+v", record)
	}
	for _, rel := range []string{
		"extension.json", "install.json",
		"commands/deploy.md", "hooks/guard.sh", "mcp/fs.json",
		"skills/checklist/SKILL.md",
	} {
		if _, err := os.Stat(filepath.Join(record.Dir, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("bundle missing %s: %v", rel, err)
		}
	}
	if len(record.Skills) != 1 || record.Skills[0].Name != "checklist-skill" || record.Skills[0].Dir != "checklist" {
		t.Fatalf("skill provenance should record frontmatter name and dir: %+v", record.Skills)
	}

	manager := skill.NewSkillManager()
	if err := manager.LoadAgentFromStore(store, "agent-1"); err != nil {
		t.Fatal(err)
	}
	loaded, ok := manager.GetForAgent("agent-1", "checklist-skill")
	if !ok || !strings.Contains(loaded.Markdown, "1.0.0") {
		t.Fatalf("bundled skill did not load: %+v", loaded)
	}
}

func TestExtensionInstall_SourceWithSpaces(t *testing.T) {
	requireGit(t)
	installer, _ := newTestInstaller(t, false)
	parent := t.TempDir()
	repo := filepath.Join(parent, "my repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	initGitRepo(t, repo)
	writeExtensionFiles(t, repo, "spaced-ext", "1.0.0", "checklist")
	commitAll(t, repo, "init")

	if _, err := installer.Install(context.Background(), repo, ""); err != nil {
		t.Fatalf("local dir with spaces: %v", err)
	}
	fileURL := "file://" + filepath.ToSlash(repo)
	installer2, _ := newTestInstaller(t, false)
	if _, err := installer2.Install(context.Background(), fileURL, ""); err != nil {
		t.Fatalf("file URL with spaces: %v", err)
	}
}

func TestExtensionInstall_BundleOnlyWithoutStore(t *testing.T) {
	requireGit(t)
	installer, _ := newTestInstaller(t, false)
	repo := buildExtensionRepo(t, "bundle-only", "1.0.0")
	record, err := installer.Install(context.Background(), repo, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(record.Skills) != 0 {
		t.Fatalf("no store was attached, so no skill should be recorded: %+v", record.Skills)
	}
	if _, err := os.Stat(filepath.Join(record.Dir, "skills", "checklist", "SKILL.md")); err != nil {
		t.Fatal("bundle should be self-contained without a store")
	}
}

func TestExtensionInstall_Duplicate(t *testing.T) {
	requireGit(t)
	installer, _ := newTestInstaller(t, false)
	repo := buildExtensionRepo(t, "test-ext", "1.0.0")
	if _, err := installer.Install(context.Background(), repo, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := installer.Install(context.Background(), repo, ""); !errors.Is(err, ErrExtensionExists) {
		t.Fatalf("want ErrExtensionExists, got %v", err)
	}
}

func TestExtensionInstall_RefBranch(t *testing.T) {
	requireGit(t)
	installer, _ := newTestInstaller(t, false)
	repo := buildExtensionRepo(t, "test-ext", "1.0.0")
	runGit(t, repo, "checkout", "-qb", "feature")
	writeExtensionFiles(t, repo, "test-ext", "9.9.9", "checklist")
	commitAll(t, repo, "feature version")

	record, err := installer.Install(context.Background(), repo, "feature")
	if err != nil {
		t.Fatal(err)
	}
	if record.Manifest.Version != "9.9.9" || record.Ref != "feature" {
		t.Fatalf("ref not honored: %+v", record)
	}
}

func TestExtensionInstall_InvalidManifestLeavesNoPartial(t *testing.T) {
	requireGit(t)
	installer, store := newTestInstaller(t, true)
	repo := t.TempDir()
	initGitRepo(t, repo)
	writeExtensionFiles(t, repo, "test-ext", "1.0.0", "checklist")
	bad := `{"name":"test-ext","version":"1.0.0","skills":[{"path":"../escape"}]}`
	if err := os.WriteFile(filepath.Join(repo, ExtensionManifestName), []byte(bad), 0o644); err != nil {
		t.Fatal(err)
	}
	commitAll(t, repo, "bad manifest")

	if _, err := installer.Install(context.Background(), repo, ""); err == nil {
		t.Fatal("invalid manifest should fail")
	}
	if _, err := os.Stat(filepath.Join(installer.Root, "test-ext")); !os.IsNotExist(err) {
		t.Fatal("no bundle should remain after validation failure")
	}
	entries, err := os.ReadDir(installer.Root)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".staging-") {
			t.Fatalf("staging leaked: %s", entry.Name())
		}
	}
	skills, err := store.List("agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(skills) != 0 {
		t.Fatalf("no skills should be registered: %+v", skills)
	}
}

func TestExtensionInstall_MissingManifest(t *testing.T) {
	requireGit(t)
	installer, _ := newTestInstaller(t, false)
	repo := t.TempDir()
	initGitRepo(t, repo)
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("no manifest"), 0o644); err != nil {
		t.Fatal(err)
	}
	commitAll(t, repo, "init")
	if _, err := installer.Install(context.Background(), repo, ""); err == nil {
		t.Fatal("missing manifest should fail")
	}
}

func TestExtensionInstall_SymlinkDeclaredFileRejected(t *testing.T) {
	requireGit(t)
	if runtime.GOOS == "windows" {
		t.Skip("git symlink fixtures require unix")
	}
	installer, _ := newTestInstaller(t, false)
	repo := buildExtensionRepo(t, "test-ext", "1.0.0")
	secret := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(secret, []byte("PRIVATE KEY"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(repo, "commands", "deploy.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(repo, "commands", "deploy.md")); err != nil {
		t.Fatal(err)
	}
	commitAll(t, repo, "symlinked command")

	if _, err := installer.Install(context.Background(), repo, ""); err == nil {
		t.Fatal("symlinked declared file should be rejected")
	}
	entries, _ := os.ReadDir(installer.Root)
	for _, entry := range entries {
		if entry.Name() == "test-ext" {
			t.Fatal("bundle should not exist after symlink rejection")
		}
	}
}

func TestExtensionInstall_SymlinkSkillTreeRejected(t *testing.T) {
	requireGit(t)
	if runtime.GOOS == "windows" {
		t.Skip("git symlink fixtures require unix")
	}
	installer, store := newTestInstaller(t, true)
	repo := buildExtensionRepo(t, "test-ext", "1.0.0")

	outside := t.TempDir()
	outsideSkill := filepath.Join(outside, "private")
	if err := os.MkdirAll(outsideSkill, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outsideSkill, "SKILL.md"), []byte("---\nname: private\ndescription: d\n---\n\nSECRET\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(repo, "skills", "checklist")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideSkill, filepath.Join(repo, "skills", "checklist")); err != nil {
		t.Fatal(err)
	}
	commitAll(t, repo, "symlinked skill dir")
	if _, err := installer.Install(context.Background(), repo, ""); err == nil {
		t.Fatal("symlinked skill directory should be rejected")
	}

	repo2 := buildExtensionRepo(t, "interior-ext", "1.0.0")
	if err := os.Remove(filepath.Join(repo2, "skills", "checklist", "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outsideSkill, "SKILL.md"), filepath.Join(repo2, "skills", "checklist", "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	commitAll(t, repo2, "interior symlink")
	if _, err := installer.Install(context.Background(), repo2, ""); err == nil {
		t.Fatal("interior SKILL.md symlink should be rejected")
	}
	skills, err := store.List("agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(skills) != 0 {
		t.Fatalf("no skill should be registered: %+v", skills)
	}
}

func TestExtensionUpdate(t *testing.T) {
	requireGit(t)
	installer, store := newTestInstaller(t, true)
	repo := buildExtensionRepo(t, "test-ext", "1.0.0")
	first, err := installer.Install(context.Background(), repo, "")
	if err != nil {
		t.Fatal(err)
	}

	writeExtensionFiles(t, repo, "test-ext", "2.0.0", "checklist")
	commitAll(t, repo, "version 2")
	updated, err := installer.Update(context.Background(), "test-ext")
	if err != nil {
		t.Fatal(err)
	}
	if updated.Manifest.Version != "2.0.0" || updated.Commit == first.Commit {
		t.Fatalf("update did not advance: %+v", updated)
	}
	manager := skill.NewSkillManager()
	if err := manager.LoadAgentFromStore(store, "agent-1"); err != nil {
		t.Fatal(err)
	}
	loaded, ok := manager.GetForAgent("agent-1", "checklist-skill")
	if !ok || !strings.Contains(loaded.Markdown, "2.0.0") {
		t.Fatalf("store skill not updated: %+v", loaded)
	}
	list, err := installer.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Manifest.Version != "2.0.0" {
		t.Fatalf("unexpected list: %+v", list)
	}
	entries, _ := os.ReadDir(installer.Root)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") {
			t.Fatalf("staging/trash leaked: %s", entry.Name())
		}
	}
}

func TestExtensionUpdate_InvalidNewManifestLeavesOld(t *testing.T) {
	requireGit(t)
	installer, store := newTestInstaller(t, true)
	repo := buildExtensionRepo(t, "test-ext", "1.0.0")
	if _, err := installer.Install(context.Background(), repo, ""); err != nil {
		t.Fatal(err)
	}
	bad := `{"name":"test-ext","version":"2.0.0","skills":[{"path":"../escape"}]}`
	if err := os.WriteFile(filepath.Join(repo, ExtensionManifestName), []byte(bad), 0o644); err != nil {
		t.Fatal(err)
	}
	commitAll(t, repo, "bad update")

	if _, err := installer.Update(context.Background(), "test-ext"); err == nil {
		t.Fatal("invalid update should fail")
	}
	current, err := installer.Get("test-ext")
	if err != nil {
		t.Fatal(err)
	}
	if current.Manifest.Version != "1.0.0" {
		t.Fatalf("old bundle should be intact: %+v", current)
	}
	skills, err := store.List("agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(skills) != 1 || !strings.Contains(skills[0].Markdown, "1.0.0") {
		t.Fatalf("old skill should be intact: %+v", skills)
	}
}

func TestExtensionUpdate_NameMismatch(t *testing.T) {
	requireGit(t)
	installer, _ := newTestInstaller(t, false)
	repo := buildExtensionRepo(t, "test-ext", "1.0.0")
	if _, err := installer.Install(context.Background(), repo, ""); err != nil {
		t.Fatal(err)
	}
	writeExtensionFiles(t, repo, "renamed-ext", "2.0.0", "checklist")
	commitAll(t, repo, "rename")
	if _, err := installer.Update(context.Background(), "test-ext"); err == nil {
		t.Fatal("name mismatch should fail")
	}
	if _, err := installer.Get("test-ext"); err != nil {
		t.Fatal("old bundle should remain")
	}
}

func TestExtensionUpdate_SkillSwapRollback(t *testing.T) {
	requireGit(t)
	installer, store := newTestInstaller(t, true)
	repo := buildExtensionRepo(t, "test-ext", "1.0.0")
	if _, err := installer.Install(context.Background(), repo, ""); err != nil {
		t.Fatal(err)
	}
	partition := store.PartitionPath("agent-1")
	userDir := filepath.Join(partition, "checklist2")
	if err := os.MkdirAll(userDir, 0o755); err != nil {
		t.Fatal(err)
	}
	userSkill := "---\nname: user-skill\ndescription: user\n---\n\nUser content.\n"
	if err := os.WriteFile(filepath.Join(userDir, "SKILL.md"), []byte(userSkill), 0o644); err != nil {
		t.Fatal(err)
	}

	writeExtensionFiles(t, repo, "test-ext", "2.0.0", "checklist2")
	commitAll(t, repo, "renamed skill dir")
	if _, err := installer.Update(context.Background(), "test-ext"); err == nil {
		t.Fatal("skill collision should fail the update")
	}
	current, err := installer.Get("test-ext")
	if err != nil {
		t.Fatal(err)
	}
	if current.Manifest.Version != "1.0.0" {
		t.Fatalf("bundle should stay at v1: %+v", current)
	}
	skills, err := store.List("agent-1")
	if err != nil {
		t.Fatal(err)
	}
	var restored, user bool
	for _, sk := range skills {
		if sk.Name == "checklist-skill" && strings.Contains(sk.Markdown, "1.0.0") {
			restored = true
		}
		if sk.Name == "user-skill" {
			user = true
		}
	}
	if !restored {
		t.Fatalf("old skill should be restored: %+v", skills)
	}
	if !user {
		t.Fatalf("user skill must not be removed: %+v", skills)
	}
}

func TestExtensionRemove(t *testing.T) {
	requireGit(t)
	installer, store := newTestInstaller(t, true)
	repo := buildExtensionRepo(t, "test-ext", "1.0.0")
	record, err := installer.Install(context.Background(), repo, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := installer.Remove(context.Background(), "test-ext"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(record.Dir); !os.IsNotExist(err) {
		t.Fatal("bundle should be removed")
	}
	skills, err := store.List("agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(skills) != 0 {
		t.Fatalf("skills should be unregistered: %+v", skills)
	}
	if err := installer.Remove(context.Background(), "test-ext"); !errors.Is(err, ErrExtensionNotFound) {
		t.Fatalf("want ErrExtensionNotFound, got %v", err)
	}
}

func TestExtensionListGet(t *testing.T) {
	requireGit(t)
	installer, _ := newTestInstaller(t, false)
	for _, name := range []string{"zeta-ext", "alpha-ext"} {
		repo := buildExtensionRepo(t, name, "1.0.0")
		if _, err := installer.Install(context.Background(), repo, ""); err != nil {
			t.Fatal(err)
		}
	}
	list, err := installer.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].Manifest.Name != "alpha-ext" || list[1].Manifest.Name != "zeta-ext" {
		t.Fatalf("list should be sorted: %+v", list)
	}
	got, err := installer.Get("alpha-ext")
	if err != nil || got.Manifest.Name != "alpha-ext" {
		t.Fatalf("get failed: %+v %v", got, err)
	}
	if _, err := installer.Get("ghost-ext"); !errors.Is(err, ErrExtensionNotFound) {
		t.Fatalf("want ErrExtensionNotFound, got %v", err)
	}
	if _, err := installer.Get("../escape"); err == nil {
		t.Fatal("invalid name should be rejected")
	}
}

func TestExtensionConcurrentInstallSingleWinner(t *testing.T) {
	requireGit(t)
	installer, _ := newTestInstaller(t, false)
	repo := buildExtensionRepo(t, "test-ext", "1.0.0")

	const racers = 8
	var wg sync.WaitGroup
	results := make(chan error, racers)
	for index := 0; index < racers; index++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := installer.Install(context.Background(), repo, "")
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	winners := 0
	for err := range results {
		if err == nil {
			winners++
			continue
		}
		if !errors.Is(err, ErrExtensionExists) {
			t.Fatalf("unexpected loser error: %v", err)
		}
	}
	if winners != 1 {
		t.Fatalf("want one winner, got %d", winners)
	}
}

func TestExtensionConcurrentUpdateRemove(t *testing.T) {
	requireGit(t)
	installer, store := newTestInstaller(t, true)
	repo := buildExtensionRepo(t, "test-ext", "1.0.0")
	if _, err := installer.Install(context.Background(), repo, ""); err != nil {
		t.Fatal(err)
	}
	writeExtensionFiles(t, repo, "test-ext", "2.0.0", "checklist")
	commitAll(t, repo, "v2")

	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		for index := 0; index < 4; index++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _ = installer.Update(context.Background(), "test-ext")
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = installer.Remove(context.Background(), "test-ext")
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			for index := 0; index < 20; index++ {
				if _, err := installer.List(); err != nil {
					t.Errorf("list: %v", err)
					return
				}
			}
		}()
		wg.Wait()
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("concurrent update/remove deadlocked")
	}
	list, err := installer.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) > 1 {
		t.Fatalf("at most one extension should remain: %+v", list)
	}
	skills, err := store.List("agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) == 0 && len(skills) != 0 {
		t.Fatalf("removed extension leaked skills: %+v", skills)
	}
}

func TestExtensionInstall_NullMCPConfigRejected(t *testing.T) {
	requireGit(t)
	installer, _ := newTestInstaller(t, false)
	repo := buildExtensionRepo(t, "test-ext", "1.0.0")
	if err := os.WriteFile(filepath.Join(repo, "mcp", "fs.json"), []byte("null"), 0o644); err != nil {
		t.Fatal(err)
	}
	commitAll(t, repo, "null mcp config")
	if _, err := installer.Install(context.Background(), repo, ""); err == nil {
		t.Fatal("null MCP config should be rejected")
	}
}

func TestExtensionUpdate_UnregisterOldFailureKeepsBundle(t *testing.T) {
	requireGit(t)
	installer, store := newTestInstaller(t, true)
	repo := buildExtensionRepo(t, "test-ext", "1.0.0")
	if _, err := installer.Install(context.Background(), repo, ""); err != nil {
		t.Fatal(err)
	}
	partition := store.PartitionPath("agent-1")
	skillDir := filepath.Join(partition, "checklist")
	if err := os.RemoveAll(skillDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skillDir, []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeExtensionFiles(t, repo, "test-ext", "2.0.0", "checklist")
	commitAll(t, repo, "v2")

	if _, err := installer.Update(context.Background(), "test-ext"); err == nil {
		t.Fatal("unregister-old failure should abort the update")
	}
	current, err := installer.Get("test-ext")
	if err != nil {
		t.Fatal(err)
	}
	if current.Manifest.Version != "1.0.0" {
		t.Fatalf("bundle should stay at v1: %+v", current)
	}
}

func TestExtensionRemove_StoreAttachedAfterInstallKeepsUserSkill(t *testing.T) {
	requireGit(t)
	installer, _ := newTestInstaller(t, false)
	repo := buildExtensionRepo(t, "test-ext", "1.0.0")
	record, err := installer.Install(context.Background(), repo, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(record.Skills) != 0 {
		t.Fatalf("no store was attached, so no skill should be recorded: %+v", record.Skills)
	}

	store := skill.NewStore(t.TempDir())
	userDir := filepath.Join(store.PartitionPath("agent-1"), "checklist")
	if err := os.MkdirAll(userDir, 0o755); err != nil {
		t.Fatal(err)
	}
	userSkill := "---\nname: user-skill\ndescription: user\n---\n\nUser-owned checklist.\n"
	if err := os.WriteFile(filepath.Join(userDir, "SKILL.md"), []byte(userSkill), 0o644); err != nil {
		t.Fatal(err)
	}
	installer.Skills = store
	installer.AgentID = "agent-1"

	if err := installer.Remove(context.Background(), "test-ext"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(userDir, "SKILL.md")); err != nil {
		t.Fatalf("Remove deleted the user's own skill: %v", err)
	}
	skills, err := store.List("agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(skills) != 1 || skills[0].Name != "user-skill" {
		t.Fatalf("user skill must survive Remove: %+v", skills)
	}
}

func TestExtensionRemove_ReattachedStoreKeepsUserSkill(t *testing.T) {
	requireGit(t)
	installer, _ := newTestInstaller(t, true)
	repo := buildExtensionRepo(t, "test-ext", "1.0.0")
	if _, err := installer.Install(context.Background(), repo, ""); err != nil {
		t.Fatal(err)
	}

	replacement := skill.NewStore(t.TempDir())
	userDir := filepath.Join(replacement.PartitionPath("agent-1"), "checklist")
	if err := os.MkdirAll(userDir, 0o755); err != nil {
		t.Fatal(err)
	}
	userSkill := "---\nname: user-skill\ndescription: user\n---\n\nUser-owned checklist.\n"
	if err := os.WriteFile(filepath.Join(userDir, "SKILL.md"), []byte(userSkill), 0o644); err != nil {
		t.Fatal(err)
	}
	installer.Skills = replacement

	if err := installer.Remove(context.Background(), "test-ext"); err != nil {
		t.Fatal(err)
	}
	skills, err := replacement.List("agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(skills) != 1 || skills[0].Name != "user-skill" {
		t.Fatalf("Remove must not clean a store attached after install: %+v", skills)
	}
}

func TestExtensionRemove_PartitionChangeKeepsUserSkill(t *testing.T) {
	requireGit(t)
	installer, store := newTestInstaller(t, true)
	repo := buildExtensionRepo(t, "test-ext", "1.0.0")
	if _, err := installer.Install(context.Background(), repo, ""); err != nil {
		t.Fatal(err)
	}

	userDir := filepath.Join(store.PartitionPath("agent-2"), "checklist")
	if err := os.MkdirAll(userDir, 0o755); err != nil {
		t.Fatal(err)
	}
	userSkill := "---\nname: user-skill\ndescription: user\n---\n\nUser-owned checklist.\n"
	if err := os.WriteFile(filepath.Join(userDir, "SKILL.md"), []byte(userSkill), 0o644); err != nil {
		t.Fatal(err)
	}
	installer.AgentID = "agent-2"

	if err := installer.Remove(context.Background(), "test-ext"); err != nil {
		t.Fatal(err)
	}
	skills, err := store.List("agent-2")
	if err != nil {
		t.Fatal(err)
	}
	if len(skills) != 1 || skills[0].Name != "user-skill" {
		t.Fatalf("Remove must not clean a different partition: %+v", skills)
	}
}

func TestExtensionRemove_ReusedSkillDirKeepsPersonalSkill(t *testing.T) {
	requireGit(t)
	installer, store := newTestInstaller(t, true)
	repo := buildExtensionRepo(t, "test-ext", "1.0.0")
	record, err := installer.Install(context.Background(), repo, "")
	if err != nil {
		t.Fatal(err)
	}

	// iluv7's repro on PR #332: remove the bundled skill, then reuse its
	// directory basename for a personal skill in the same partition.
	if err := store.Remove("agent-1", "checklist-skill"); err != nil {
		t.Fatal(err)
	}
	personalSrc := filepath.Join(t.TempDir(), "checklist")
	if err := os.MkdirAll(personalSrc, 0o755); err != nil {
		t.Fatal(err)
	}
	personal := "---\nname: personal-checklist\ndescription: personal\n---\n\nMy own checklist.\n"
	if err := os.WriteFile(filepath.Join(personalSrc, "SKILL.md"), []byte(personal), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := store.AddDir("agent-1", personalSrc); err != nil {
		t.Fatal(err)
	}

	if err := installer.Remove(context.Background(), "test-ext"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(record.Dir); !os.IsNotExist(err) {
		t.Fatal("bundle should be removed")
	}
	skills, err := store.List("agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(skills) != 1 || skills[0].Name != "personal-checklist" {
		t.Fatalf("uninstall must not delete a personal skill that reused the directory: %+v", skills)
	}
	if !strings.Contains(skills[0].Markdown, "My own checklist.") {
		t.Fatalf("personal skill content must survive: %+v", skills[0])
	}
}

func TestExtensionRemove_UnreadablePartitionFailsClosed(t *testing.T) {
	if runtime.GOOS == "windows" {
		// The non-IsNotExist ReadDir branch is POSIX-specific: ReadDir of a
		// regular file fails with ENOTDIR on POSIX, while on Windows ENOTDIR
		// is ERROR_PATH_NOT_FOUND (syscall/zerrors_windows.go), which Go maps
		// to ErrNotExist, so List legitimately treats the partition as absent
		// and cleanup skips the recorded skill. The fail-closed path stays
		// covered on POSIX CI.
		t.Skip("ReadDir of a regular file is a non-IsNotExist error only on POSIX")
	}
	requireGit(t)
	installer, store := newTestInstaller(t, true)
	repo := buildExtensionRepo(t, "test-ext", "1.0.0")
	record, err := installer.Install(context.Background(), repo, "")
	if err != nil {
		t.Fatal(err)
	}

	// Replace the partition with a regular file so cleanup cannot list it
	// and verify which skill the recorded directory currently holds.
	partition := store.PartitionPath("agent-1")
	if err := os.RemoveAll(partition); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(partition, []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := installer.Remove(context.Background(), "test-ext"); err == nil {
		t.Fatal("unverifiable skill cleanup must fail closed")
	}
	if _, err := os.Stat(filepath.Join(record.Dir, "install.json")); err != nil {
		t.Fatalf("bundle must stay when skill cleanup fails: %v", err)
	}
}

func TestExtensionRemove_CleanupErrorKeepsBundle(t *testing.T) {
	requireGit(t)
	installer, store := newTestInstaller(t, true)
	repo := buildExtensionRepo(t, "test-ext", "1.0.0")
	record, err := installer.Install(context.Background(), repo, "")
	if err != nil {
		t.Fatal(err)
	}

	// Point the record at a matching skill in a directory whose basename
	// RemoveDir rejects (dot-prefixed), so cleanup fails after the ownership
	// check passes.
	hidden := filepath.Join(store.PartitionPath("agent-1"), ".hidden")
	if err := os.MkdirAll(hidden, 0o755); err != nil {
		t.Fatal(err)
	}
	hiddenSkill := "---\nname: hidden-skill\ndescription: hidden\n---\n\nHidden.\n"
	if err := os.WriteFile(filepath.Join(hidden, "SKILL.md"), []byte(hiddenSkill), 0o644); err != nil {
		t.Fatal(err)
	}
	record.Skills = []InstalledSkill{{Name: "hidden-skill", Dir: ".hidden"}}
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(record.Dir, "install.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := installer.Remove(context.Background(), "test-ext"); err == nil {
		t.Fatal("a RemoveDir failure should fail the uninstall")
	}
	if _, err := os.Stat(filepath.Join(record.Dir, "install.json")); err != nil {
		t.Fatalf("bundle must stay when skill cleanup fails: %v", err)
	}
}

func TestExtensionUpdate_SwapFailurePreservesBackup(t *testing.T) {
	requireGit(t)
	installer, store := newTestInstaller(t, true)
	repo := buildExtensionRepo(t, "test-ext", "1.0.0")
	if _, err := installer.Install(context.Background(), repo, ""); err != nil {
		t.Fatal(err)
	}
	writeExtensionFiles(t, repo, "test-ext", "2.0.0", "checklist")
	commitAll(t, repo, "version 2")

	dest := filepath.Join(installer.Root, "test-ext")
	original := extensionRename
	extensionRename = func(src, dst string) error {
		if dst == dest && filepath.Base(src) == "bundle" {
			// The blocker must make both the swap rename and the restore
			// rename fail. On POSIX, renaming a directory onto a regular
			// file fails with ENOTDIR regardless of mode. On Windows,
			// os.Rename uses MoveFileEx(MOVEFILE_REPLACE_EXISTING), which
			// replaces a writable regular file with the directory: MS-FSA
			// FileRenameInformation only rejects a target that is a
			// directory, read-only, or has an open handle, so a writable
			// blocker would let the swap succeed. The read-only mode sets
			// FILE_ATTRIBUTE_READONLY, forcing the replace to fail with
			// access denied on Windows too. os.Remove clears the attribute
			// when deleting, so t.TempDir cleanup still removes the blocker.
			if err := os.WriteFile(dest, []byte("blocker"), 0o444); err != nil {
				return err
			}
		}
		return os.Rename(src, dst)
	}
	defer func() { extensionRename = original }()

	_, err := installer.Update(context.Background(), "test-ext")
	if err == nil {
		t.Fatal("swap onto a blocked destination should fail")
	}
	backups, globErr := filepath.Glob(filepath.Join(installer.Root, ".trash-*", "old"))
	if globErr != nil {
		t.Fatal(globErr)
	}
	if len(backups) != 1 {
		t.Fatalf("old bundle backup must be preserved, found %v", backups)
	}
	if !strings.Contains(err.Error(), backups[0]) {
		t.Fatalf("error must point at the backup %s: %v", backups[0], err)
	}
	backupRecord, readErr := readExtensionRecord(backups[0])
	if readErr != nil {
		t.Fatalf("backup should hold the old bundle: %v", readErr)
	}
	if backupRecord.Manifest.Version != "1.0.0" {
		t.Fatalf("backup should be the old bundle: %+v", backupRecord)
	}
	if data, readErr := os.ReadFile(dest); readErr != nil || string(data) != "blocker" {
		t.Fatalf("destination should still hold the blocker, got %q (%v)", data, readErr)
	}
	skills, listErr := store.List("agent-1")
	if listErr != nil {
		t.Fatal(listErr)
	}
	if len(skills) != 1 || !strings.Contains(skills[0].Markdown, "1.0.0") {
		t.Fatalf("old skill should be restored from the preserved backup: %+v", skills)
	}
}

func TestExtensionUpdate_DetachedStoreKeepsProvenanceForLaterRemove(t *testing.T) {
	requireGit(t)
	installer, store := newTestInstaller(t, true)
	repo := buildExtensionRepo(t, "test-ext", "1.0.0")
	if _, err := installer.Install(context.Background(), repo, ""); err != nil {
		t.Fatal(err)
	}
	writeExtensionFiles(t, repo, "test-ext", "2.0.0", "checklist")
	commitAll(t, repo, "version 2")

	installer.Skills = nil
	if _, err := installer.Update(context.Background(), "test-ext"); err != nil {
		t.Fatal(err)
	}
	skills, err := store.List("agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(skills) != 1 || skills[0].Name != "checklist-skill" {
		t.Fatalf("detached Update must not touch the original store: %+v", skills)
	}

	installer.Skills = store
	if err := installer.Remove(context.Background(), "test-ext"); err != nil {
		t.Fatal(err)
	}
	skills, err = store.List("agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(skills) != 0 {
		t.Fatalf("carried-forward provenance must let Remove clean the original store: %+v", skills)
	}
}

func TestExtensionUpdate_FailedSwapDoesNotRestoreIntoReattachedStore(t *testing.T) {
	requireGit(t)
	installer, _ := newTestInstaller(t, true)
	repo := buildExtensionRepo(t, "test-ext", "1.0.0")
	if _, err := installer.Install(context.Background(), repo, ""); err != nil {
		t.Fatal(err)
	}
	writeExtensionFiles(t, repo, "test-ext", "2.0.0", "checklist")
	commitAll(t, repo, "version 2")

	replacement := skill.NewStore(t.TempDir())
	userDir := filepath.Join(replacement.PartitionPath("agent-1"), "userdir")
	if err := os.MkdirAll(userDir, 0o755); err != nil {
		t.Fatal(err)
	}
	userSkill := "---\nname: user-skill\ndescription: user\n---\n\nUser-owned skill.\n"
	if err := os.WriteFile(filepath.Join(userDir, "SKILL.md"), []byte(userSkill), 0o644); err != nil {
		t.Fatal(err)
	}
	installer.Skills = replacement

	dest := filepath.Join(installer.Root, "test-ext")
	original := extensionRename
	extensionRename = func(src, dst string) error {
		if dst == dest && filepath.Base(src) == "bundle" {
			return errors.New("injected swap failure")
		}
		return os.Rename(src, dst)
	}
	defer func() { extensionRename = original }()

	if _, err := installer.Update(context.Background(), "test-ext"); err == nil {
		t.Fatal("injected swap failure should fail the update")
	}
	skills, err := replacement.List("agent-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, sk := range skills {
		if sk.Name == "checklist-skill" {
			t.Fatalf("restore must not write the old skill into a reattached store: %+v", skills)
		}
	}
	if len(skills) != 1 || skills[0].Name != "user-skill" {
		t.Fatalf("user skill must survive the failed update: %+v", skills)
	}
}

func TestExtensionRemove_LegacyRecordWithoutPartitionStillCleans(t *testing.T) {
	requireGit(t)
	installer, store := newTestInstaller(t, true)
	repo := buildExtensionRepo(t, "test-ext", "1.0.0")
	record, err := installer.Install(context.Background(), repo, "")
	if err != nil {
		t.Fatal(err)
	}
	recordPath := filepath.Join(record.Dir, "install.json")
	data, err := os.ReadFile(recordPath)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	delete(raw, "skill_partition")
	out, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(recordPath, out, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := installer.Remove(context.Background(), "test-ext"); err != nil {
		t.Fatal(err)
	}
	skills, err := store.List("agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(skills) != 0 {
		t.Fatalf("legacy record without skill_partition should still clean the same partition: %+v", skills)
	}
}

func TestExtensionInstall_SymlinkManifestRejected(t *testing.T) {
	requireGit(t)
	if runtime.GOOS == "windows" {
		t.Skip("git symlink fixtures require unix")
	}
	installer, _ := newTestInstaller(t, false)
	repo := buildExtensionRepo(t, "test-ext", "1.0.0")
	manifestPath := filepath.Join(repo, ExtensionManifestName)
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), ExtensionManifestName)
	if err := os.WriteFile(outside, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(manifestPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, manifestPath); err != nil {
		t.Fatal(err)
	}
	commitAll(t, repo, "symlinked manifest")

	_, err = installer.Install(context.Background(), repo, "")
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("symlinked extension manifest should be rejected with a symlink error, got %v", err)
	}
	entries, _ := os.ReadDir(installer.Root)
	for _, entry := range entries {
		if entry.Name() == "test-ext" {
			t.Fatal("bundle should not exist after manifest symlink rejection")
		}
	}
}

func TestReadRepoManifest_SymlinkRejected(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink fixtures require unix")
	}
	repoDir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "manifest.json")
	valid := []byte(`{"name":"ext","version":"1.0.0","commands":[{"name":"c","path":"commands/c.md"}]}`)
	if err := os.WriteFile(outside, valid, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repoDir, ExtensionManifestName)); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, _, err := readRepoManifest(repoDir); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("symlinked manifest should be rejected with a symlink error, got %v", err)
	}
}

func TestReadRepoManifest_NotRegularFile(t *testing.T) {
	repoDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(repoDir, ExtensionManifestName), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readRepoManifest(repoDir); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("directory manifest should be rejected as irregular, got %v", err)
	}
}
