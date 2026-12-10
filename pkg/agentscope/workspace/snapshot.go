package workspace

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
)

// Snapshotter is an optional capability for explicitly selected workspace files.
// Callers must serialize changes to paths and their ancestors during each operation.
// Between operations, edits may come from any source, including shell commands.
type Snapshotter interface {
	Snapshot(context.Context, []string) (*Snapshot, error)
	Diff(context.Context, *Snapshot) ([]FileChange, error)
	Restore(context.Context, *Snapshot) ([]string, error)
}

var _ Snapshotter = (*LocalWorkspace)(nil)

const maxUntrackedBytes = 2 << 20

// Snapshot is an immutable, in-memory record belonging to one LocalWorkspace.
type Snapshot struct {
	owner    *LocalWorkspace
	rootInfo fs.FileInfo
	files    []savedFile
	skipped  []string
}

type savedFile struct {
	name    string
	path    string
	present bool
	mode    fs.FileMode
	data    []byte
}

type snapshotEntry struct {
	path          string
	info          fs.FileInfo
	missingParent string // nearest existing parent of an absent path
}

// Skipped returns the oversized untracked paths excluded from this snapshot.
func (s *Snapshot) Skipped() []string { return slices.Clone(s.skipped) }

// FileChange describes a working-tree change relative to a snapshot.
// Kind is "added", "deleted" or "modified" (contents or permissions).
type FileChange struct{ Path, Kind string }

// Snapshot captures the current contents and permission bits of selected regular
// files, or their absence. Paths must be clean, slash-separated, and relative.
// Parent directories must be listable to resolve the actual entry names.
// On Windows and macOS, ambiguous names for missing files on case-insensitive filesystems are rejected.
// In a non-Git workspace every file is considered untracked.
func (w *LocalWorkspace) Snapshot(ctx context.Context, paths []string) (*Snapshot, error) {
	root, err := os.OpenRoot(w.basePath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	info, err := root.Stat(".")
	if err != nil {
		return nil, err
	}
	base, err := w.snapshotBase()
	if err != nil {
		return nil, err
	}
	s := &Snapshot{owner: w, rootInfo: info}
	names := slices.Clone(paths)
	slices.Sort(names)
	for _, name := range names {
		if err := validateSnapshotName(name); err != nil {
			return nil, err
		}
	}
	entries, err := inspectSnapshotPaths(ctx, root, names)
	if err != nil {
		return nil, err
	}
	for i, name := range names {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entry := entries[i]
		fi := entry.info
		f := savedFile{name: name, path: entry.path, present: fi != nil}
		if fi != nil {
			if fi.Size() > maxUntrackedBytes {
				tracked, err := snapshotTracked(ctx, base, entry.path)
				if err != nil {
					return nil, err
				}
				if !tracked {
					s.skipped = append(s.skipped, name)
					continue
				}
			}
			f.mode = fi.Mode().Perm()
			f.data, err = root.ReadFile(entry.path)
			if err != nil {
				return nil, err
			}
		}
		s.files = append(s.files, f)
	}
	return s, ctx.Err()
}

func validateSnapshotName(name string) error {
	if !fs.ValidPath(name) || name == "." || !filepath.IsLocal(name) || strings.ContainsAny(name, "\\:") {
		return fmt.Errorf("%w: %q", ErrPathEscape, name)
	}
	for _, part := range strings.Split(name, "/") {
		if gitComponent(part) || strings.TrimRight(part, ". ") != part {
			return fmt.Errorf("%w: %q", ErrPathEscape, name)
		}
	}
	return nil
}

func (w *LocalWorkspace) snapshotBase() (string, error) {
	base, err := filepath.EvalSymlinks(w.basePath)
	if err != nil {
		return "", err
	}
	for dir := base; ; dir = filepath.Dir(dir) {
		if gitComponent(filepath.Base(dir)) {
			return "", ErrPathEscape
		}
		if err := rejectGitDirectory(os.DirFS(dir)); err != nil {
			return "", err
		}
		if dir == filepath.Dir(dir) {
			return base, nil
		}
	}
}

func gitComponent(part string) bool {
	return strings.EqualFold(part, ".git") || strings.EqualFold(part, "git~1")
}

// Consult only the index, and only when the size limit matters.
func snapshotTracked(ctx context.Context, base, name string) (bool, error) {
	target := filepath.Join(base, filepath.FromSlash(name))
	repo := filepath.Dir(target)
	for {
		_, err := os.Lstat(filepath.Join(repo, ".git"))
		if err == nil {
			break
		}
		if !os.IsNotExist(err) {
			return false, err
		}
		if repo == filepath.Dir(repo) {
			return false, nil
		}
		repo = filepath.Dir(repo)
	}
	relative, err := filepath.Rel(repo, target)
	if err != nil {
		return false, err
	}
	relative = filepath.ToSlash(relative)
	// A case-only rename in the working tree can leave the old spelling in
	// the index. Query at the repository root for matches in parent names too.
	prefix := relative
	// Git's icase lookup folds ASCII. For a Unicode case variant, query the
	// enclosing subtree and apply Go's case folding to the returned names.
	if i := strings.IndexFunc(relative, func(r rune) bool {
		return r > unicode.MaxASCII && unicode.SimpleFold(r) != r
	}); i >= 0 {
		prefix = path.Dir(relative[:i])
	}
	args := []string{"--no-optional-locks", "-c", "core.fsmonitor=false", "ls-files", "--cached", "-z", "--"}
	if prefix != "." {
		args = append(args, ":(icase,literal)"+prefix)
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = repo
	for _, v := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(v), "GIT_") {
			cmd.Env = append(cmd.Env, v)
		}
	}
	out, err := cmd.Output()
	if err != nil {
		return false, fmt.Errorf("classify snapshot path %q: %w", name, err)
	}
	var aliases []string
	for item := range bytes.SplitSeq(out, []byte{0}) {
		indexed := string(item)
		if indexed == relative {
			return true, nil
		}
		if strings.EqualFold(indexed, relative) {
			aliases = append(aliases, indexed)
		}
	}
	if len(aliases) == 0 {
		return false, nil
	}
	root, err := os.OpenRoot(repo)
	if err != nil {
		return false, err
	}
	defer func() { _ = root.Close() }()
	dirs := make(map[string][]fs.DirEntry)
	selected, err := inspectSnapshotPath(root, dirs, relative)
	if err != nil {
		return false, err
	}
	for _, alias := range aliases {
		entry, err := inspectSnapshotPath(root, dirs, alias)
		if err == nil && entry.info != nil && entry.path == selected.path {
			return true, nil
		}
	}
	return false, nil
}

// Separate Git directories, bare repositories and linked worktree metadata
// need not be named ".git". Refuse their contents regardless of location.
func rejectGitDirectory(dir fs.FS) error {
	head, err := fs.Stat(dir, "HEAD")
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !head.Mode().IsRegular() {
		return nil
	}
	// A linked worktree's administration directory has both a commondir and
	// a gitdir marker. Ordinary directories can have a HEAD and a commondir.
	common, err := fs.Stat(dir, "commondir")
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err == nil && common.Mode().IsRegular() {
		link, err := fs.Stat(dir, "gitdir")
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if err == nil && link.Mode().IsRegular() {
			return fmt.Errorf("%w: Git worktree directory", ErrPathEscape)
		}
	}
	// Shared administrative directories (including bare repositories) have both.
	for _, name := range []string{"objects", "refs"} {
		info, err := fs.Stat(dir, name)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if err != nil || !info.IsDir() {
			return nil
		}
	}
	return fmt.Errorf("%w: Git administrative directory", ErrPathEscape)
}

func inspectSnapshotPaths(ctx context.Context, root *os.Root, names []string) ([]snapshotEntry, error) {
	dirs := make(map[string][]fs.DirEntry)
	foldCase := make(map[string]bool)
	selected := make(map[string]string, len(names))
	keys := make([]string, 0, len(names))
	entries := make([]snapshotEntry, 0, len(names))
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entry, err := inspectSnapshotPath(root, dirs, name)
		if err != nil {
			return nil, err
		}
		key := entry.path
		if parent := entry.missingParent; parent != "" {
			fold, ok := foldCase[parent]
			if !ok {
				fold, err = snapshotFoldMissingNames(root, parent)
				if err != nil {
					return nil, err
				}
				foldCase[parent] = fold
			}
			if fold {
				suffix := strings.TrimPrefix(entry.path, parent+"/")
				key = path.Join(parent, strings.ToUpper(suffix))
			}
		}
		if previous, ok := selected[key]; ok {
			return nil, fmt.Errorf("snapshot paths %q and %q select the same entry", previous, name)
		}
		selected[key] = name
		keys = append(keys, key)
		entries = append(entries, entry)
	}
	for _, key := range keys {
		for dir := path.Dir(key); dir != "."; dir = path.Dir(dir) {
			if name, ok := selected[dir]; ok {
				return nil, fmt.Errorf("overlapping snapshot paths at %q", name)
			}
		}
	}
	return entries, nil
}

// Inspect each existing component without following symlinks, preserving the
// spelling of its directory entry. An absent suffix retains its input spelling.
func inspectSnapshotPath(root *os.Root, dirs map[string][]fs.DirEntry, name string) (snapshotEntry, error) {
	dir, rest := ".", name
	for {
		part, tail, more := strings.Cut(rest, "/")
		prefix := path.Join(dir, part)
		info, err := root.Lstat(prefix)
		if os.IsNotExist(err) {
			return snapshotEntry{path: path.Join(dir, rest), missingParent: dir}, nil
		}
		if err != nil {
			return snapshotEntry{}, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return snapshotEntry{}, fmt.Errorf("%w: symlink %q", ErrPathEscape, prefix)
		}
		spelling, err := snapshotEntryName(root, dirs, dir, part, info)
		if err != nil {
			return snapshotEntry{}, err
		}
		prefix = path.Join(dir, spelling)
		if err := validateSnapshotName(prefix); err != nil {
			return snapshotEntry{}, err
		}
		if !more {
			if !info.Mode().IsRegular() {
				return snapshotEntry{}, fmt.Errorf("snapshot path %q is not a regular file", name)
			}
			return snapshotEntry{path: prefix, info: info}, nil
		}
		if !info.IsDir() {
			return snapshotEntry{}, fmt.Errorf("snapshot parent %q is not a directory", prefix)
		}
		sub, err := fs.Sub(root.FS(), prefix)
		if err != nil {
			return snapshotEntry{}, err
		}
		if err := rejectGitDirectory(sub); err != nil {
			return snapshotEntry{}, err
		}
		dir, rest = prefix, tail
	}
}

func snapshotEntryName(root *os.Root, dirs map[string][]fs.DirEntry, dir, name string, info fs.FileInfo) (string, error) {
	entries, ok := dirs[dir]
	if !ok {
		var err error
		entries, err = fs.ReadDir(root.FS(), dir)
		if err != nil {
			return "", err
		}
		dirs[dir] = entries
	}
	_, exact := slices.BinarySearchFunc(entries, name, func(entry fs.DirEntry, want string) int {
		return strings.Compare(entry.Name(), want)
	})
	if exact {
		return name, nil
	}
	var matchingName string
	for _, entry := range entries {
		if !strings.EqualFold(entry.Name(), name) {
			continue
		}
		actual, err := entry.Info()
		if err != nil {
			return "", err
		}
		if os.SameFile(info, actual) {
			if matchingName != "" {
				return "", fmt.Errorf("ambiguous snapshot path %q", path.Join(dir, name))
			}
			matchingName = entry.Name()
		}
	}
	if matchingName == "" {
		return "", fmt.Errorf("use the directory entry spelling for snapshot path %q", path.Join(dir, name))
	}
	return matchingName, nil
}

func (w *LocalWorkspace) snapshotRoot(s *Snapshot) (*os.Root, error) {
	if s == nil || s.owner != w {
		return nil, fmt.Errorf("snapshot belongs to another workspace")
	}
	root, err := os.OpenRoot(w.basePath)
	if err != nil {
		return nil, err
	}
	info, err := root.Stat(".")
	if err != nil || !os.SameFile(s.rootInfo, info) {
		_ = root.Close()
		return nil, fmt.Errorf("snapshot workspace root changed")
	}
	if _, err := w.snapshotBase(); err != nil {
		_ = root.Close()
		return nil, err
	}
	return root, nil
}

func (s *Snapshot) inspect(ctx context.Context, root *os.Root) ([]snapshotEntry, error) {
	names := make([]string, len(s.files))
	for i := range s.files {
		names[i] = s.files[i].path
	}
	return inspectSnapshotPaths(ctx, root, names)
}

func (f *savedFile) change(root *os.Root, entry snapshotEntry) (string, error) {
	info := entry.info
	switch {
	case info == nil && f.present:
		return "deleted", nil
	case info == nil:
		return "", nil
	case !f.present:
		return "added", nil
	case info.Size() != int64(len(f.data)) || info.Mode().Perm() != f.mode:
		return "modified", nil
	}
	b, err := root.ReadFile(entry.path)
	if err != nil {
		return "", err
	}
	if !bytes.Equal(b, f.data) {
		return "modified", nil
	}
	return "", nil
}

// Diff returns changes to recorded files in path order.
func (w *LocalWorkspace) Diff(ctx context.Context, s *Snapshot) ([]FileChange, error) {
	root, err := w.snapshotRoot(s)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	entries, err := s.inspect(ctx, root)
	if err != nil {
		return nil, err
	}
	var changes []FileChange
	for i := range s.files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		f := &s.files[i]
		kind, err := f.change(root, entries[i])
		if err != nil {
			return nil, err
		}
		if kind != "" {
			changes = append(changes, FileChange{f.name, kind})
		}
	}
	return changes, ctx.Err()
}

// Restore validates the full plan, then restores changed files in path order.
// A recorded absence removes the current regular file regardless of authorship.
// Recreating a file also recreates missing parent directories. On error the
// result lists completed file changes, and restoration can be retried.
func (w *LocalWorkspace) Restore(ctx context.Context, s *Snapshot) ([]string, error) {
	root, err := w.snapshotRoot(s)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	entries, err := s.inspect(ctx, root)
	if err != nil {
		return nil, err
	}
	var plan []int
	for i := range s.files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		f := &s.files[i]
		kind, err := f.change(root, entries[i])
		if err != nil {
			return nil, err
		}
		if kind != "" {
			plan = append(plan, i)
		}
	}
	var done []string
	for _, i := range plan {
		if err := ctx.Err(); err != nil {
			return done, err
		}
		f, target := &s.files[i], entries[i].path
		if f.present {
			err = f.replace(root, target)
		} else {
			err = root.Remove(target)
		}
		if err != nil {
			return done, fmt.Errorf("restore %q: %w", f.name, err)
		}
		done = append(done, f.name)
	}
	return done, ctx.Err()
}

// Replace the directory entry instead of truncating it, preserving hard-linked
// siblings. Keep the temporary file private until its contents are complete.
func (f *savedFile) replace(root *os.Root, target string) error {
	dir := path.Dir(target)
	if err := root.MkdirAll(dir, 0755); err != nil {
		return err
	}
	parent, err := root.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	name := ".snapshot-" + rand.Text()
	tmp, err := parent.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = parent.Remove(name) }()
	_, err = tmp.Write(f.data)
	if err == nil {
		err = tmp.Chmod(f.mode)
	}
	closeErr := tmp.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return renameSnapshotFile(parent, name, path.Base(target))
}
