package workspace

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s: %v: %s", strings.Join(args, " "), dir, err, out)
	}
	return string(out)
}

func newGitRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q")
	gitIn(t, dir, "config", "user.email", "test@example.com")
	gitIn(t, dir, "config", "user.name", "Test")
	gitIn(t, dir, "config", "commit.gpgsign", "false")
	if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, dir, "add", "base.txt")
	gitIn(t, dir, "commit", "-q", "-m", "initial")
	gitIn(t, dir, "branch", "-M", "main")
	return dir
}

func newWorktreeService(t *testing.T, base string, opts ...WorktreeOption) *WorktreeService {
	t.Helper()
	opts = append([]WorktreeOption{WithWorktreeRoot(filepath.Join(t.TempDir(), "worktrees"))}, opts...)
	s, err := NewWorktreeService(base, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func worktreeListedAt(t *testing.T, base, path string) bool {
	t.Helper()
	want, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat worktree %s: %v", path, err)
	}
	for _, line := range strings.Split(gitIn(t, base, "worktree", "list", "--porcelain"), "\n") {
		listed, ok := strings.CutPrefix(line, "worktree ")
		if !ok {
			continue
		}
		info, err := os.Stat(filepath.FromSlash(strings.TrimSpace(listed)))
		if err == nil && os.SameFile(info, want) {
			return true
		}
	}
	return false
}

func TestWorktreeEnterExit(t *testing.T) {
	base := newGitRepo(t)
	s := newWorktreeService(t, base)
	ctx := context.Background()

	wt, err := s.Enter(ctx, "feat")
	if err != nil {
		t.Fatal(err)
	}
	if wt.Name() != "feat" || wt.Branch() != "asg/feat" {
		t.Fatalf("handle = %+v", wt)
	}
	if _, err := os.Stat(filepath.Join(wt.Path(), "base.txt")); err != nil {
		t.Fatalf("worktree checkout missing base.txt: %v", err)
	}
	if !worktreeListedAt(t, base, wt.Path()) {
		t.Fatal("git worktree list does not contain the new worktree")
	}
	if err := s.Exit(ctx, "feat"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(wt.Path()); !os.IsNotExist(err) {
		t.Fatalf("worktree path should be removed, stat err = %v", err)
	}
	if _, ok := s.Get("feat"); ok {
		t.Fatal("worktree still tracked after exit")
	}
	// Branch deleted: re-enter with the same name succeeds.
	if _, err := s.Enter(ctx, "feat"); err != nil {
		t.Fatalf("re-enter after exit: %v", err)
	}
}

func TestWorktreeMergeBack(t *testing.T) {
	base := newGitRepo(t)
	s := newWorktreeService(t, base)
	ctx := context.Background()
	wt, err := s.Enter(ctx, "feat")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt.Path(), "feature.txt"), []byte("feature"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, wt.Path(), "add", "feature.txt")
	gitIn(t, wt.Path(), "commit", "-q", "-m", "add feature")

	if err := s.MergeBack(ctx, "feat"); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(base, "feature.txt"))
	if err != nil || string(got) != "feature" {
		t.Fatalf("merged feature.txt = %q, %v", got, err)
	}
}

func TestWorktreeMergeConflictAborts(t *testing.T) {
	base := newGitRepo(t)
	s := newWorktreeService(t, base)
	ctx := context.Background()
	wt, err := s.Enter(ctx, "feat")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt.Path(), "base.txt"), []byte("worktree"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, wt.Path(), "commit", "-q", "-am", "worktree change")
	if err := os.WriteFile(filepath.Join(base, "base.txt"), []byte("main-change"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, base, "commit", "-q", "-am", "main change")

	if err := s.MergeBack(ctx, "feat"); err == nil {
		t.Fatal("expected merge conflict error")
	}
	// Merge aborted: base keeps its own content and is not mid-merge.
	got, _ := os.ReadFile(filepath.Join(base, "base.txt"))
	if string(got) != "main-change" {
		t.Fatalf("base.txt = %q, want main-change", got)
	}
	if _, err := os.Stat(filepath.Join(base, ".git", "MERGE_HEAD")); !os.IsNotExist(err) {
		t.Fatalf("merge should be aborted, MERGE_HEAD stat err = %v", err)
	}
}

func TestWorktreePinProtectsExit(t *testing.T) {
	base := newGitRepo(t)
	s := newWorktreeService(t, base)
	ctx := context.Background()
	if _, err := s.Enter(ctx, "feat"); err != nil {
		t.Fatal(err)
	}
	if err := s.Pin("feat"); err != nil {
		t.Fatal(err)
	}
	if err := s.Exit(ctx, "feat"); !errors.Is(err, ErrWorktreePinned) {
		t.Fatalf("pinned exit err = %v", err)
	}
	info, _ := s.Get("feat")
	if !info.Pinned {
		t.Fatal("info should report pinned")
	}
	if err := s.Unpin("feat"); err != nil {
		t.Fatal(err)
	}
	if err := s.Exit(ctx, "feat"); err != nil {
		t.Fatalf("unpinned exit: %v", err)
	}
}

func TestWorktreeExcludeProtectsMerge(t *testing.T) {
	base := newGitRepo(t)
	s := newWorktreeService(t, base)
	ctx := context.Background()
	if _, err := s.Enter(ctx, "feat"); err != nil {
		t.Fatal(err)
	}
	if err := s.Exclude("feat"); err != nil {
		t.Fatal(err)
	}
	if err := s.MergeBack(ctx, "feat"); !errors.Is(err, ErrWorktreeExcluded) {
		t.Fatalf("excluded merge err = %v", err)
	}
	if err := s.Include("feat"); err != nil {
		t.Fatal(err)
	}
	if err := s.MergeBack(ctx, "feat"); err != nil {
		t.Fatalf("included merge: %v", err)
	}
}

func TestWorktreeCapacityAndErrors(t *testing.T) {
	base := newGitRepo(t)
	s := newWorktreeService(t, base, WithMaxWorktrees(1))
	ctx := context.Background()
	if _, err := s.Enter(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Enter(ctx, "b"); !errors.Is(err, ErrWorktreeFull) {
		t.Fatalf("over-capacity err = %v", err)
	}
	if _, err := s.Enter(ctx, "a"); !errors.Is(err, ErrWorktreeExists) {
		t.Fatalf("duplicate err = %v", err)
	}
	if _, err := s.Enter(ctx, "../bad"); !errors.Is(err, ErrInvalidWorktreeName) {
		t.Fatalf("invalid name err = %v", err)
	}
	if _, err := s.Enter(ctx, "a..b"); !errors.Is(err, ErrInvalidWorktreeName) {
		t.Fatalf("dot-dot name err = %v", err)
	}
	if err := s.Exit(ctx, "missing"); !errors.Is(err, ErrWorktreeNotFound) {
		t.Fatalf("exit missing err = %v", err)
	}
	if err := s.Pin("missing"); !errors.Is(err, ErrWorktreeNotFound) {
		t.Fatalf("pin missing err = %v", err)
	}
	if err := s.MergeBack(ctx, "missing"); !errors.Is(err, ErrWorktreeNotFound) {
		t.Fatalf("merge missing err = %v", err)
	}
	if len(s.List()) != 1 {
		t.Fatalf("List = %d, want 1", len(s.List()))
	}
}

func TestWorktreeConcurrentEnter(t *testing.T) {
	base := newGitRepo(t)
	s := newWorktreeService(t, base, WithMaxWorktrees(20))
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			name := string(rune('a' + n))
			if _, err := s.Enter(ctx, name); err != nil {
				t.Errorf("Enter(%q): %v", name, err)
			}
		}(i)
	}
	wg.Wait()
	if len(s.List()) != 6 {
		t.Fatalf("List = %d, want 6", len(s.List()))
	}
}

func TestNewWorktreeServiceNotGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir() // not a git repository
	if _, err := NewWorktreeService(dir); err == nil {
		t.Fatal("expected error for non-git directory")
	}
}
