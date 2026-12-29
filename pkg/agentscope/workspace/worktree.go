package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// WorktreeService manages linked git worktrees over a base repository (B10).
// It provides enter/exit/pin/exclude/merge-back so an agent can work in an
// isolated checkout and later merge the result back or discard it. It is the
// general service behind the SpawnIsolationWorktree intent; it does not change
// agent.Spawn behavior.
//
// Worktrees are created under a private root directory outside the base working
// tree, each on its own branch. The number of live worktrees is bounded. Pinned
// worktrees are protected from Exit; excluded worktrees are protected from
// MergeBack. The service is safe for concurrent use; a single mutex serializes
// mutations and git operations.
//
// Git must be installed and basePath must be a git repository with at least one
// commit. Callers should skip worktree operations when git is unavailable.
type WorktreeService struct {
	base         string
	root         string
	branchPrefix string
	max          int

	mu    sync.Mutex
	trees map[string]*worktreeEntry
}

type worktreeEntry struct {
	name     string
	path     string
	branch   string
	pinned   bool
	excluded bool
}

// WorktreeInfo is a read-only snapshot of a managed worktree.
type WorktreeInfo struct {
	Name     string
	Path     string
	Branch   string
	Pinned   bool
	Excluded bool
}

// Worktree is a handle to a created worktree. Path is the checkout directory;
// callers can root a LocalWorkspace there to run isolated file operations.
type Worktree struct {
	name   string
	path   string
	branch string
}

// Name returns the worktree name.
func (w *Worktree) Name() string { return w.name }

// Path returns the worktree checkout directory.
func (w *Worktree) Path() string { return w.path }

// Branch returns the worktree branch.
func (w *Worktree) Branch() string { return w.branch }

// Worktree sentinel errors.
var (
	ErrGitUnavailable      = errors.New("workspace: git is not available")
	ErrWorktreeNotFound    = errors.New("workspace: worktree not found")
	ErrWorktreeExists      = errors.New("workspace: worktree already exists")
	ErrWorktreePinned      = errors.New("workspace: worktree is pinned")
	ErrWorktreeExcluded    = errors.New("workspace: worktree is excluded")
	ErrWorktreeFull        = errors.New("workspace: worktree capacity exceeded")
	ErrInvalidWorktreeName = errors.New("workspace: invalid worktree name")
)

var worktreeNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// WorktreeOption configures a WorktreeService.
type WorktreeOption func(*WorktreeService)

// WithWorktreeRoot sets the directory under which worktrees are created. An
// empty path is ignored. The default is a sibling ".asg-worktrees/<base>" dir.
func WithWorktreeRoot(root string) WorktreeOption {
	return func(s *WorktreeService) {
		if root != "" {
			s.root = root
		}
	}
}

// WithMaxWorktrees bounds the number of live worktrees. n must be positive;
// non-positive values are ignored. The default is 8.
func WithMaxWorktrees(n int) WorktreeOption {
	return func(s *WorktreeService) {
		if n > 0 {
			s.max = n
		}
	}
}

// WithBranchPrefix sets the prefix for worktree branch names. An empty prefix
// is ignored. The default is "asg".
func WithBranchPrefix(prefix string) WorktreeOption {
	return func(s *WorktreeService) {
		if prefix != "" {
			s.branchPrefix = prefix
		}
	}
}

// NewWorktreeService creates a worktree service over the git repository at
// basePath. It returns ErrGitUnavailable when git is not installed and an error
// when basePath is not a git repository.
func NewWorktreeService(basePath string, opts ...WorktreeOption) (*WorktreeService, error) {
	if _, err := exec.LookPath("git"); err != nil {
		return nil, ErrGitUnavailable
	}
	base, err := filepath.Abs(basePath)
	if err != nil {
		return nil, fmt.Errorf("workspace: resolve worktree base: %w", err)
	}
	s := &WorktreeService{
		base:         base,
		root:         filepath.Join(filepath.Dir(base), ".asg-worktrees", filepath.Base(base)),
		branchPrefix: "asg",
		max:          8,
		trees:        make(map[string]*worktreeEntry),
	}
	for _, opt := range opts {
		opt(s)
	}
	if err := runGit(context.Background(), base, "rev-parse", "--git-dir"); err != nil {
		return nil, fmt.Errorf("workspace: %q is not a git repository: %w", base, err)
	}
	return s, nil
}

// Enter creates a linked worktree named name on a new branch from the base
// repository's HEAD. It fails with ErrWorktreeExists for a duplicate name and
// ErrWorktreeFull when at capacity.
func (s *WorktreeService) Enter(ctx context.Context, name string) (*Worktree, error) {
	if !worktreeNameRe.MatchString(name) || strings.Contains(name, "..") {
		return nil, fmt.Errorf("%w: %q", ErrInvalidWorktreeName, name)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.trees[name]; ok {
		return nil, fmt.Errorf("%w: %q", ErrWorktreeExists, name)
	}
	if len(s.trees) >= s.max {
		return nil, fmt.Errorf("%w: capacity %d", ErrWorktreeFull, s.max)
	}
	path := filepath.Join(s.root, name)
	branch := s.branchPrefix + "/" + name
	if err := os.MkdirAll(s.root, 0o755); err != nil {
		return nil, fmt.Errorf("workspace: create worktree root: %w", err)
	}
	if err := runGit(ctx, s.base, "worktree", "add", "-b", branch, path); err != nil {
		return nil, fmt.Errorf("workspace: enter worktree %q: %w", name, err)
	}
	s.trees[name] = &worktreeEntry{name: name, path: path, branch: branch}
	return &Worktree{name: name, path: path, branch: branch}, nil
}

// Exit removes a worktree and deletes its branch, discarding any unmerged
// commits. Use MergeBack first to preserve work. Pinned worktrees are protected.
func (s *WorktreeService) Exit(ctx context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.trees[name]
	if !ok {
		return fmt.Errorf("%w: %q", ErrWorktreeNotFound, name)
	}
	if entry.pinned {
		return fmt.Errorf("%w: %q", ErrWorktreePinned, name)
	}
	if err := runGit(ctx, s.base, "worktree", "remove", "--force", entry.path); err != nil {
		return fmt.Errorf("workspace: exit worktree %q: %w", name, err)
	}
	if err := runGit(ctx, s.base, "branch", "-D", entry.branch); err != nil {
		return fmt.Errorf("workspace: delete worktree branch %q: %w", entry.branch, err)
	}
	delete(s.trees, name)
	return nil
}

// Pin protects a worktree from Exit.
func (s *WorktreeService) Pin(name string) error {
	return s.setFlag(name, func(e *worktreeEntry) { e.pinned = true })
}

// Unpin clears the pin on a worktree.
func (s *WorktreeService) Unpin(name string) error {
	return s.setFlag(name, func(e *worktreeEntry) { e.pinned = false })
}

// Exclude protects a worktree from MergeBack.
func (s *WorktreeService) Exclude(name string) error {
	return s.setFlag(name, func(e *worktreeEntry) { e.excluded = true })
}

// Include clears the exclusion on a worktree.
func (s *WorktreeService) Include(name string) error {
	return s.setFlag(name, func(e *worktreeEntry) { e.excluded = false })
}

func (s *WorktreeService) setFlag(name string, fn func(*worktreeEntry)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.trees[name]
	if !ok {
		return fmt.Errorf("%w: %q", ErrWorktreeNotFound, name)
	}
	fn(entry)
	return nil
}

// MergeBack merges the worktree's branch into the base repository's current
// branch with a non-fast-forward merge. Excluded worktrees are protected. On a
// merge conflict it aborts the merge to leave the base clean and returns an
// error.
func (s *WorktreeService) MergeBack(ctx context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.trees[name]
	if !ok {
		return fmt.Errorf("%w: %q", ErrWorktreeNotFound, name)
	}
	if entry.excluded {
		return fmt.Errorf("%w: %q", ErrWorktreeExcluded, name)
	}
	message := fmt.Sprintf("Merge worktree branch %q", entry.branch)
	if err := runGit(ctx, s.base, "merge", "--no-ff", "-m", message, entry.branch); err != nil {
		_ = runGit(ctx, s.base, "merge", "--abort")
		return fmt.Errorf("workspace: merge back worktree %q: %w", name, err)
	}
	return nil
}

// List returns a snapshot of all managed worktrees, sorted by name.
func (s *WorktreeService) List() []WorktreeInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]WorktreeInfo, 0, len(s.trees))
	for _, entry := range s.trees {
		out = append(out, worktreeInfo(entry))
	}
	slices.SortFunc(out, func(a, b WorktreeInfo) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// Get returns a snapshot of the named worktree.
func (s *WorktreeService) Get(name string) (WorktreeInfo, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.trees[name]
	if !ok {
		return WorktreeInfo{}, false
	}
	return worktreeInfo(entry), true
}

func worktreeInfo(entry *worktreeEntry) WorktreeInfo {
	return WorktreeInfo{
		Name:     entry.name,
		Path:     entry.path,
		Branch:   entry.branch,
		Pinned:   entry.pinned,
		Excluded: entry.excluded,
	}
}

// runGit runs a git command in dir with a sanitized environment that drops
// repository-locating variables so an inherited GIT_DIR cannot redirect the
// operation away from the intended repository.
func runGit(ctx context.Context, dir string, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	for _, entry := range os.Environ() {
		upper := strings.ToUpper(entry)
		if strings.HasPrefix(upper, "GIT_DIR=") || strings.HasPrefix(upper, "GIT_WORK_TREE=") ||
			strings.HasPrefix(upper, "GIT_INDEX_FILE=") || strings.HasPrefix(upper, "GIT_COMMON_DIR=") {
			continue
		}
		cmd.Env = append(cmd.Env, entry)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, bytes.TrimSpace(out))
	}
	return nil
}
