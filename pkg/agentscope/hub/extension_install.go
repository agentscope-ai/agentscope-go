package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/internal/fsutil"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/skill"
)

// Sentinel errors returned by the extension installer.
var (
	// ErrExtensionExists signals an install destination already in use.
	ErrExtensionExists = errors.New("hub: extension already installed")
	// ErrExtensionNotFound signals no installed extension under the name.
	ErrExtensionNotFound = errors.New("hub: extension not found")
)

// extensionRename performs the bundle swap renames; tests override it to
// inject filesystem failures mid-swap.
var extensionRename = os.Rename

// ExtensionInstaller installs extension bundles from git sources into Root.
// Mutating operations serialize on an in-process per-root lock; cross-process
// locking and crash reconciliation are out of scope (see the design doc).
type ExtensionInstaller struct {
	Root string

	// Skills optionally registers bundled skills into this store so agents
	// can load them. Nil installs the self-contained bundle only.
	Skills *skill.Store

	// AgentID is the store partition used when Skills is set ("" = default).
	AgentID string
}

// NewExtensionInstaller creates an installer rooted at the given directory.
func NewExtensionInstaller(root string) (*ExtensionInstaller, error) {
	if strings.TrimSpace(root) == "" {
		return nil, fmt.Errorf("hub: installer root is required")
	}
	return &ExtensionInstaller{Root: root}, nil
}

// InstalledSkill records one bundled skill by frontmatter name and directory
// basename; lifecycle removal uses the directory identity.
type InstalledSkill struct {
	Name string `json:"name"`
	Dir  string `json:"dir"`
}

// InstalledExtension is an installed bundle and its provenance record.
type InstalledExtension struct {
	Manifest       ExtensionManifest `json:"manifest"`
	Source         string            `json:"source"`
	Ref            string            `json:"ref,omitempty"`
	Commit         string            `json:"commit"`
	InstalledAt    time.Time         `json:"installed_at"`
	Skills         []InstalledSkill  `json:"skills,omitempty"`
	SkillPartition string            `json:"skill_partition,omitempty"`
	Dir            string            `json:"-"`
}

var (
	installerRootsMu   sync.Mutex
	installerRootLocks = map[string]*sync.Mutex{}
)

// installerLockForRoot serializes mutations per install root. The key is
// normalized (Abs + EvalSymlinks) so aliased roots share one lock.
func installerLockForRoot(root string) *sync.Mutex {
	key := root
	if abs, err := filepath.Abs(root); err == nil {
		key = abs
		if resolved, err := filepath.EvalSymlinks(abs); err == nil {
			key = resolved
		}
	}
	installerRootsMu.Lock()
	defer installerRootsMu.Unlock()
	lock, ok := installerRootLocks[key]
	if !ok {
		lock = &sync.Mutex{}
		installerRootLocks[key] = lock
	}
	return lock
}

// Install clones the source, validates its manifest and materializes the
// bundle at Root/<name>. Source may be an https:// URL, a file:// URL or an
// existing local directory; ref is an optional branch or tag. A pre-existing
// destination is ErrExtensionExists. Failures roll back registered skills and
// staging.
func (in *ExtensionInstaller) Install(ctx context.Context, source, ref string) (*InstalledExtension, error) {
	sourceURL, err := normalizeExtensionSource(source)
	if err != nil {
		return nil, err
	}
	if err := validateExtensionRef(ref); err != nil {
		return nil, err
	}
	lock := installerLockForRoot(in.Root)
	lock.Lock()
	defer lock.Unlock()
	return in.installLocked(ctx, source, sourceURL, ref)
}

func (in *ExtensionInstaller) installLocked(ctx context.Context, source, sourceURL, ref string) (*InstalledExtension, error) {
	if err := os.MkdirAll(in.Root, 0o755); err != nil {
		return nil, fmt.Errorf("hub: create install root: %w", err)
	}
	staging, err := os.MkdirTemp(in.Root, ".staging-")
	if err != nil {
		return nil, fmt.Errorf("hub: create staging dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(staging) }()

	repoDir := filepath.Join(staging, "repo")
	if err := cloneExtensionSource(ctx, sourceURL, ref, repoDir); err != nil {
		return nil, err
	}
	manifest, manifestData, err := readRepoManifest(repoDir)
	if err != nil {
		return nil, err
	}
	dest := filepath.Join(in.Root, manifest.Name)
	if _, err := os.Lstat(dest); err == nil {
		return nil, fmt.Errorf("%w: %q", ErrExtensionExists, manifest.Name)
	}
	commit, err := extensionCommit(ctx, repoDir)
	if err != nil {
		return nil, err
	}
	bundleDir := filepath.Join(staging, "bundle")
	if err := materializeBundle(repoDir, manifest, manifestData, bundleDir); err != nil {
		return nil, err
	}
	record := &InstalledExtension{
		Manifest:    *manifest,
		Source:      source,
		Ref:         ref,
		Commit:      commit,
		InstalledAt: time.Now().UTC(),
	}
	if err := writeExtensionRecord(bundleDir, record); err != nil {
		return nil, err
	}
	registered, err := in.registerSkills(bundleDir, manifest)
	if err != nil {
		_ = in.unregisterSkills(registered, skillPartitionKey(in.Skills, in.AgentID))
		return nil, err
	}
	record.Skills = registered
	record.SkillPartition = skillPartitionKey(in.Skills, in.AgentID)
	if err := writeExtensionRecord(bundleDir, record); err != nil {
		_ = in.unregisterSkills(registered, skillPartitionKey(in.Skills, in.AgentID))
		return nil, err
	}
	if err := os.Rename(bundleDir, dest); err != nil {
		_ = in.unregisterSkills(registered, skillPartitionKey(in.Skills, in.AgentID))
		return nil, fmt.Errorf("hub: install extension %q: %w", manifest.Name, err)
	}
	record.Dir = dest
	return record, nil
}

// Update re-clones the recorded source/ref and swaps in the new bundle. A
// failed clone or validation leaves everything untouched; a failed skill swap
// removes partially added new skills and restores the old ones best-effort
// (errors joined). The manifest name must match the installed name.
func (in *ExtensionInstaller) Update(ctx context.Context, name string) (*InstalledExtension, error) {
	if !validExtensionName(name) {
		return nil, fmt.Errorf("hub: invalid extension name %q", name)
	}
	lock := installerLockForRoot(in.Root)
	lock.Lock()
	defer lock.Unlock()

	dest := filepath.Join(in.Root, name)
	old, err := readExtensionRecord(dest)
	if err != nil {
		return nil, err
	}
	sourceURL, err := normalizeExtensionSource(old.Source)
	if err != nil {
		return nil, err
	}
	if err := validateExtensionRef(old.Ref); err != nil {
		return nil, err
	}

	staging, err := os.MkdirTemp(in.Root, ".staging-")
	if err != nil {
		return nil, fmt.Errorf("hub: create staging dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(staging) }()

	repoDir := filepath.Join(staging, "repo")
	if err := cloneExtensionSource(ctx, sourceURL, old.Ref, repoDir); err != nil {
		return nil, err
	}
	manifest, manifestData, err := readRepoManifest(repoDir)
	if err != nil {
		return nil, err
	}
	if manifest.Name != name {
		return nil, fmt.Errorf("hub: updated manifest name %q does not match installed %q", manifest.Name, name)
	}
	commit, err := extensionCommit(ctx, repoDir)
	if err != nil {
		return nil, err
	}
	bundleDir := filepath.Join(staging, "bundle")
	if err := materializeBundle(repoDir, manifest, manifestData, bundleDir); err != nil {
		return nil, err
	}
	record := &InstalledExtension{
		Manifest:    *manifest,
		Source:      old.Source,
		Ref:         old.Ref,
		Commit:      commit,
		InstalledAt: time.Now().UTC(),
	}
	if err := writeExtensionRecord(bundleDir, record); err != nil {
		return nil, err
	}

	if err := in.unregisterSkills(old.Skills, old.SkillPartition); err != nil {
		return nil, errors.Join(
			fmt.Errorf("hub: remove old extension skills: %w", err),
			in.restoreSkills(dest, old),
		)
	}
	registered, err := in.registerSkills(bundleDir, manifest)
	if err != nil {
		return nil, errors.Join(
			err,
			in.unregisterSkills(registered, skillPartitionKey(in.Skills, in.AgentID)),
			in.restoreSkills(dest, old),
		)
	}
	record.Skills = registered
	record.SkillPartition = skillPartitionKey(in.Skills, in.AgentID)
	if in.Skills == nil {
		record.Skills = old.Skills
		record.SkillPartition = old.SkillPartition
	}
	if err := writeExtensionRecord(bundleDir, record); err != nil {
		return nil, errors.Join(
			err,
			in.unregisterSkills(registered, skillPartitionKey(in.Skills, in.AgentID)),
			in.restoreSkills(dest, old),
		)
	}

	trash, err := os.MkdirTemp(in.Root, ".trash-")
	if err != nil {
		return nil, errors.Join(
			fmt.Errorf("hub: create trash dir: %w", err),
			in.unregisterSkills(registered, skillPartitionKey(in.Skills, in.AgentID)),
			in.restoreSkills(dest, old),
		)
	}
	if err := extensionRename(dest, filepath.Join(trash, "old")); err != nil {
		_ = os.RemoveAll(trash)
		return nil, errors.Join(
			fmt.Errorf("hub: stage old extension: %w", err),
			in.unregisterSkills(registered, skillPartitionKey(in.Skills, in.AgentID)),
			in.restoreSkills(dest, old),
		)
	}
	if err := extensionRename(bundleDir, dest); err != nil {
		backup := filepath.Join(trash, "old")
		restoreErr := extensionRename(backup, dest)
		if restoreErr != nil {
			return nil, errors.Join(
				fmt.Errorf("hub: swap extension bundle: %w", err),
				fmt.Errorf("hub: restore old extension (backup kept at %s): %w", backup, restoreErr),
				in.unregisterSkills(registered, skillPartitionKey(in.Skills, in.AgentID)),
				in.restoreSkills(backup, old),
			)
		}
		_ = os.RemoveAll(trash)
		return nil, errors.Join(
			fmt.Errorf("hub: swap extension bundle: %w", err),
			in.unregisterSkills(registered, skillPartitionKey(in.Skills, in.AgentID)),
			in.restoreSkills(dest, old),
		)
	}
	_ = os.RemoveAll(trash)
	record.Dir = dest
	return record, nil
}

// Remove unregisters the recorded skills and deletes the bundle directory.
func (in *ExtensionInstaller) Remove(_ context.Context, name string) error {
	if !validExtensionName(name) {
		return fmt.Errorf("hub: invalid extension name %q", name)
	}
	lock := installerLockForRoot(in.Root)
	lock.Lock()
	defer lock.Unlock()

	dest := filepath.Join(in.Root, name)
	record, err := readExtensionRecord(dest)
	if err != nil {
		return err
	}
	if err := in.unregisterSkills(record.Skills, record.SkillPartition); err != nil {
		return fmt.Errorf("hub: remove extension skills: %w", err)
	}
	if err := os.RemoveAll(dest); err != nil {
		return fmt.Errorf("hub: remove extension %q: %w", name, err)
	}
	return nil
}

// List returns the installed extensions ordered by name. Dot-prefixed staging
// and trash entries are invisible; transient absence mid-swap is tolerated.
func (in *ExtensionInstaller) List() ([]InstalledExtension, error) {
	entries, err := os.ReadDir(in.Root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("hub: read install root: %w", err)
	}
	var out []InstalledExtension
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		record, err := readExtensionRecord(filepath.Join(in.Root, entry.Name()))
		if err != nil {
			continue
		}
		out = append(out, *record)
	}
	sort.Slice(out, func(left, right int) bool { return out[left].Manifest.Name < out[right].Manifest.Name })
	return out, nil
}

// Get returns one installed extension by name.
func (in *ExtensionInstaller) Get(name string) (*InstalledExtension, error) {
	if !validExtensionName(name) {
		return nil, fmt.Errorf("hub: invalid extension name %q", name)
	}
	return readExtensionRecord(filepath.Join(in.Root, name))
}

func readExtensionRecord(dir string) (*InstalledExtension, error) {
	data, err := os.ReadFile(filepath.Join(dir, "install.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: %q", ErrExtensionNotFound, filepath.Base(dir))
		}
		return nil, fmt.Errorf("hub: read install record: %w", err)
	}
	var record InstalledExtension
	if err := json.Unmarshal(data, &record); err != nil {
		return nil, fmt.Errorf("hub: parse install record: %w", err)
	}
	record.Dir = dir
	return &record, nil
}

func writeExtensionRecord(bundleDir string, record *InstalledExtension) error {
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return fmt.Errorf("hub: encode install record: %w", err)
	}
	if err := fsutil.WriteFileAtomic(filepath.Join(bundleDir, "install.json"), data, 0o644); err != nil {
		return fmt.Errorf("hub: write install record: %w", err)
	}
	return nil
}

func readRepoManifest(repoDir string) (*ExtensionManifest, []byte, error) {
	// The manifest gets the same symlink guard as declared files: os.ReadFile
	// would follow an extension.json symlink out of the clone (a link to an
	// endless device such as /dev/zero would exhaust memory).
	path, err := safeRepoPath(repoDir, ExtensionManifestName)
	if err != nil {
		return nil, nil, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, nil, fmt.Errorf("hub: read extension manifest: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("hub: extension manifest is not a regular file: %s", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("hub: read extension manifest: %w", err)
	}
	manifest, err := ParseExtensionManifest(data)
	if err != nil {
		return nil, nil, err
	}
	return manifest, data, nil
}

// registerSkills copies bundled skill directories into the store partition
// (when set) and records their frontmatter names and directory basenames.
func (in *ExtensionInstaller) registerSkills(bundleDir string, manifest *ExtensionManifest) ([]InstalledSkill, error) {
	var installed []InstalledSkill
	for _, entry := range manifest.Skills {
		skillDir := filepath.Join(bundleDir, filepath.FromSlash(entry.Path))
		loader := skill.NewLocalSkillLoader(skillDir, false)
		skills, err := loader.LoadSkills()
		if err != nil || len(skills) == 0 {
			return installed, fmt.Errorf("hub: bundled skill %q does not parse", entry.Path)
		}
		if in.Skills == nil {
			continue
		}
		if err := in.Skills.AddDir(in.AgentID, skillDir); err != nil {
			return installed, fmt.Errorf("hub: register skill %q: %w", entry.Path, err)
		}
		installed = append(installed, InstalledSkill{Name: skills[0].Name, Dir: filepath.Base(entry.Path)})
	}
	return installed, nil
}

// unregisterSkills removes recorded skill directories, but only from the store
// partition they were registered into and only while the directory still holds
// the registered skill. A non-empty partition that differs from the currently
// attached store/partition is left untouched; an empty partition (legacy
// record) falls back to the current store. A directory that is gone, no longer
// parses, or now holds a different skill because its basename was reused is
// skipped, so uninstall never deletes an unrelated user skill.
func (in *ExtensionInstaller) unregisterSkills(recorded []InstalledSkill, partition string) error {
	if len(recorded) == 0 || in.Skills == nil {
		return nil
	}
	if partition != "" && partition != skillPartitionKey(in.Skills, in.AgentID) {
		return nil
	}
	current, err := in.Skills.List(in.AgentID)
	if err != nil {
		return fmt.Errorf("hub: list skills before cleanup: %w", err)
	}
	names := make(map[string]string, len(current))
	for _, sk := range current {
		names[filepath.Base(sk.Dir)] = sk.Name
	}
	var errs []error
	for _, item := range recorded {
		if name, ok := names[item.Dir]; !ok || name != item.Name {
			continue
		}
		if err := in.Skills.RemoveDir(in.AgentID, item.Dir); err != nil && !errors.Is(err, skill.ErrNotFound) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// skillPartitionKey identifies the store partition skills were registered into.
// It is empty when no store is attached; otherwise it is the canonical partition
// path so cleanup can be tied to the install-time store and agent partition.
func skillPartitionKey(store *skill.Store, agentID string) string {
	if store == nil {
		return ""
	}
	path := store.PartitionPath(agentID)
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
		if resolved, err := filepath.EvalSymlinks(abs); err == nil {
			path = resolved
		}
	}
	return path
}

// restoreSkills re-adds the old bundle's recorded skills best-effort after a
// failed swap, into the partition that originally owned them. Already-present
// directories are tolerated; a recorded skill absent from the old manifest is
// reported rather than restored from the wrong directory.
func (in *ExtensionInstaller) restoreSkills(bundleDir string, old *InstalledExtension) error {
	if in.Skills == nil || len(old.Skills) == 0 {
		return nil
	}
	if old.SkillPartition != "" && old.SkillPartition != skillPartitionKey(in.Skills, in.AgentID) {
		return nil
	}
	manifestDirs := make(map[string]string, len(old.Manifest.Skills))
	for _, entry := range old.Manifest.Skills {
		manifestDirs[filepath.Base(entry.Path)] = filepath.FromSlash(entry.Path)
	}
	var errs []error
	for _, item := range old.Skills {
		rel, ok := manifestDirs[item.Dir]
		if !ok {
			errs = append(errs, fmt.Errorf("hub: old skill %q not restorable from this bundle", item.Dir))
			continue
		}
		skillDir := filepath.Join(bundleDir, rel)
		if err := in.Skills.AddDir(in.AgentID, skillDir); err != nil && !errors.Is(err, skill.ErrAlreadyExists) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// normalizeExtensionSource accepts https/file URLs and existing local
// directories only; local directories become absolute file:// URLs so the
// same transport and --depth behavior apply. Dash-leading and ext:: sources
// are rejected before any process starts.
func normalizeExtensionSource(source string) (string, error) {
	if source == "" || strings.HasPrefix(source, "-") || strings.Contains(source, "ext::") {
		return "", fmt.Errorf("hub: invalid extension source %q", source)
	}
	if strings.HasPrefix(source, "https://") {
		parsed, err := url.Parse(source)
		if err != nil || parsed.Host == "" {
			return "", fmt.Errorf("hub: invalid https extension source %q", source)
		}
		return source, nil
	}
	if strings.HasPrefix(source, "file://") {
		return normalizeFileExtensionSource(source)
	}
	if strings.Contains(source, "://") {
		return "", fmt.Errorf("hub: unsupported extension source scheme: %q", source)
	}
	info, err := os.Stat(source)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("hub: extension source is not an existing directory or https/file URL: %q", source)
	}
	abs, err := filepath.Abs(source)
	if err != nil {
		return "", fmt.Errorf("hub: resolve extension source: %w", err)
	}
	fileURL := url.URL{Scheme: "file", Path: filepath.ToSlash(abs)}
	if !strings.HasPrefix(fileURL.Path, "/") {
		fileURL.Path = "/" + fileURL.Path
	}
	return fileURL.String(), nil
}

// normalizeFileExtensionSource canonicalizes a file:// source URL. url.Parse
// places a bare Windows drive authority (file://C:/...) in Host, so it is
// folded into the path as file:///C:/... before git sees it. Remote hosts
// other than localhost stay rejected, ".." segments are refused on either
// slash, and the path is percent-encoded so spaces survive the transport.
func normalizeFileExtensionSource(source string) (string, error) {
	parsed, err := url.Parse(source)
	if err != nil || parsed.Path == "" {
		return "", fmt.Errorf("hub: invalid file extension source %q", source)
	}
	drive := parsed.User == nil && windowsDriveAuthority(parsed.Host)
	if parsed.Host != "" && parsed.Host != "localhost" && !drive {
		return "", fmt.Errorf("hub: invalid file extension source %q", source)
	}
	if drive {
		parsed.Path = "/" + parsed.Host + parsed.Path
		parsed.Host = ""
		parsed.RawPath = ""
	}
	for _, segment := range strings.Split(strings.ReplaceAll(parsed.Path, "\\", "/"), "/") {
		if segment == ".." {
			return "", fmt.Errorf("hub: invalid file extension source %q", source)
		}
	}
	return parsed.String(), nil
}

// windowsDriveAuthority reports whether a file:// URL authority is a bare
// drive letter such as "C:" (no port or userinfo).
func windowsDriveAuthority(host string) bool {
	if len(host) != 2 || host[1] != ':' {
		return false
	}
	letter := host[0]
	return letter >= 'a' && letter <= 'z' || letter >= 'A' && letter <= 'Z'
}

func validateExtensionRef(ref string) error {
	if ref == "" {
		return nil
	}
	if strings.HasPrefix(ref, "-") || strings.HasPrefix(ref, "/") ||
		strings.Contains(ref, "..") || strings.Contains(ref, "@{") ||
		strings.HasSuffix(ref, ".") || strings.HasSuffix(ref, ".lock") {
		return fmt.Errorf("hub: invalid extension ref %q", ref)
	}
	for _, char := range ref {
		switch {
		case char >= 'a' && char <= 'z', char >= 'A' && char <= 'Z', char >= '0' && char <= '9',
			char == '.', char == '_', char == '-', char == '/':
		default:
			return fmt.Errorf("hub: invalid extension ref %q", ref)
		}
	}
	return nil
}

func cloneExtensionSource(ctx context.Context, sourceURL, ref, dest string) error {
	args := []string{"clone", "--quiet", "--depth", "1"}
	if ref != "" {
		args = append(args, "--branch", ref)
	}
	args = append(args, "--", sourceURL, dest)
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = append(os.Environ(),
		"GIT_ALLOW_PROTOCOL=https:file",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
	)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("hub: git clone failed: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

func extensionCommit(ctx context.Context, repoDir string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", repoDir, "rev-parse", "HEAD")
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("hub: git rev-parse failed: %w", err)
	}
	return strings.TrimSpace(string(output)), nil
}

// safeRepoPath resolves a declared repository-relative path, Lstat-checking
// every component so symlinks cannot redirect reads outside the repository.
func safeRepoPath(root, rel string) (string, error) {
	if !validManifestPath(rel) {
		return "", fmt.Errorf("hub: invalid manifest path %q", rel)
	}
	current := root
	for _, component := range strings.Split(rel, "/") {
		current = filepath.Join(current, component)
		info, err := os.Lstat(current)
		if err != nil {
			return "", fmt.Errorf("hub: stat extension path %q: %w", rel, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("hub: symlink not allowed in extension path %q", rel)
		}
	}
	return current, nil
}

func materializeBundle(repoDir string, manifest *ExtensionManifest, manifestData []byte, bundleDir string) error {
	if err := os.MkdirAll(bundleDir, 0o755); err != nil {
		return fmt.Errorf("hub: create bundle dir: %w", err)
	}
	if err := fsutil.WriteFileAtomic(filepath.Join(bundleDir, ExtensionManifestName), manifestData, 0o644); err != nil {
		return fmt.Errorf("hub: write bundle manifest: %w", err)
	}

	copyDeclared := func(rel string) error {
		src, err := safeRepoPath(repoDir, rel)
		if err != nil {
			return err
		}
		dst := filepath.Join(bundleDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return fmt.Errorf("hub: create bundle parent: %w", err)
		}
		return copyRegularFile(src, dst)
	}
	for _, command := range manifest.Commands {
		if err := copyDeclared(command.Path); err != nil {
			return err
		}
	}
	for _, hook := range manifest.Hooks {
		if err := copyDeclared(hook.Path); err != nil {
			return err
		}
	}
	for _, server := range manifest.MCPServers {
		if err := copyDeclared(server.Path); err != nil {
			return err
		}
		data, err := os.ReadFile(filepath.Join(bundleDir, filepath.FromSlash(server.Path)))
		if err != nil {
			return fmt.Errorf("hub: read mcp config: %w", err)
		}
		var probe map[string]any
		if err := json.Unmarshal(data, &probe); err != nil {
			return fmt.Errorf("hub: mcp config %q is not a JSON object: %w", server.Path, err)
		}
		if probe == nil {
			return fmt.Errorf("hub: mcp config %q is not a JSON object", server.Path)
		}
	}
	for _, entry := range manifest.Skills {
		src, err := safeRepoPath(repoDir, entry.Path)
		if err != nil {
			return err
		}
		info, err := os.Lstat(src)
		if err != nil {
			return fmt.Errorf("hub: stat skill path %q: %w", entry.Path, err)
		}
		if !info.IsDir() {
			return fmt.Errorf("hub: skill path is not a directory: %q", entry.Path)
		}
		if err := skill.CheckRegularTree(src); err != nil {
			return err
		}
		skillInfo, err := os.Lstat(filepath.Join(src, "SKILL.md"))
		if err != nil || !skillInfo.Mode().IsRegular() {
			return fmt.Errorf("hub: skill %q missing regular SKILL.md", entry.Path)
		}
		dst := filepath.Join(bundleDir, filepath.FromSlash(entry.Path))
		if err := copyExtensionTree(src, dst); err != nil {
			return err
		}
	}
	return nil
}

// copyExtensionTree copies a checked skill tree, rejecting symlinks and
// irregular entries outright rather than silently dropping them.
func copyExtensionTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 || entry.Type()&os.ModeIrregular != 0 {
			return fmt.Errorf("hub: symlink or irregular entry in extension tree: %s", path)
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if entry.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		return copyRegularFile(path, target)
	})
}

func copyRegularFile(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("hub: not a regular file: %s", src)
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
