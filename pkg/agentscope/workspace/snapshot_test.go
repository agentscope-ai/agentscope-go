package workspace

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
)

func TestSnapshotRoundTrip(t *testing.T) {
	w := mustWorkspace(t)
	ctx := context.Background()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = w.BasePath()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git: %v: %s", err, out)
		}
	}
	put := func(name, value string) {
		t.Helper()
		if err := w.WriteFile(ctx, name, []byte(value)); err != nil {
			t.Fatal(err)
		}
	}
	get := func(name string) []byte {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(w.BasePath(), name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	git("init", "-q")
	put("edited", "staged")
	git("add", "--", "edited")
	put("edited", "working")
	put("deleted", "restore me")
	put("other", "unrelated")
	index := get(".git/index")
	s, err := w.Snapshot(ctx, []string{"edited", "new", "deleted"})
	if err != nil {
		t.Fatal(err)
	}
	result, err := w.Execute(ctx, "echo changed > edited")
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("execute: %v %v", result, err)
	}
	put("new", "new")
	put("untouched", "new unrelated")
	if err := w.RemoveFile(ctx, "deleted"); err != nil {
		t.Fatal(err)
	}
	changes, err := w.Diff(ctx, s)
	if err != nil || !reflect.DeepEqual(changes, []FileChange{{"deleted", "deleted"}, {"edited", "modified"}, {"new", "added"}}) {
		t.Fatalf("diff: %v %v", changes, err)
	}
	done, err := w.Restore(ctx, s)
	if err != nil || !reflect.DeepEqual(done, []string{"deleted", "edited", "new"}) {
		t.Fatalf("restore: %v %v", done, err)
	}
	if string(get("edited")) != "working" || string(get("deleted")) != "restore me" || string(get("other")) != "unrelated" || string(get("untouched")) != "new unrelated" || !bytes.Equal(index, get(".git/index")) {
		t.Fatal("unexpected worktree or index")
	}
	if _, err := os.Stat(filepath.Join(w.BasePath(), "new")); !os.IsNotExist(err) {
		t.Fatalf("new: %v", err)
	}
	if again, err := w.Restore(ctx, s); err != nil || len(again) != 0 {
		t.Fatalf("repeat: %v %v", again, err)
	}
}

func TestSnapshotBoundsAndPreflight(t *testing.T) {
	w := mustWorkspace(t)
	ctx := context.Background()
	data := make([]byte, 2<<20)
	for name, b := range map[string][]byte{"a": data, "big": append(data, 1), "z": []byte("z")} {
		if err := w.WriteFile(ctx, name, b); err != nil {
			t.Fatal(err)
		}
	}
	s, err := w.Snapshot(ctx, []string{"a", "big", "z"})
	if err != nil || !reflect.DeepEqual(s.Skipped(), []string{"big"}) {
		t.Fatalf("capture: %v %v", s, err)
	}
	if _, err := mustWorkspace(t).Restore(ctx, s); err == nil {
		t.Fatal("accepted foreign snapshot")
	}
	for _, p := range []string{"../outside", ".git/index", "a/../z", "."} {
		if _, err := w.Snapshot(ctx, []string{p}); err == nil {
			t.Errorf("accepted %q", p)
		}
	}
	if err := w.WriteFile(ctx, "a", nil); err != nil {
		t.Fatal(err)
	}
	if err := w.RemoveFile(ctx, "z"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(w.BasePath(), "z"), 0755); err != nil {
		t.Fatal(err)
	}
	if done, err := w.Restore(ctx, s); err == nil || len(done) != 0 {
		t.Fatalf("invalid plan: %v %v", done, err)
	}
	if b, err := w.ReadFile(ctx, "a"); err != nil || len(b) != 0 {
		t.Fatal("partial write on preflight failure")
	}
	if err := os.Remove(filepath.Join(w.BasePath(), "z")); err != nil {
		t.Fatal(err)
	}
	if err := w.WriteFile(ctx, "big", []byte("keep")); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Restore(ctx, s); err != nil {
		t.Fatal(err)
	}
	if b, err := w.ReadFile(ctx, "a"); err != nil || len(b) != len(data) {
		t.Fatal("limit not inclusive")
	}
	if b, err := w.ReadFile(ctx, "big"); err != nil || string(b) != "keep" {
		t.Fatal("affected skipped file")
	}
}

func TestSnapshotSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires symlink privilege")
	}
	w := mustWorkspace(t)
	ctx := context.Background()
	outside := t.TempDir()
	s, err := w.Snapshot(ctx, []string{"link/file"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(w.BasePath(), "link")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"link", "link/file"} {
		if _, err := w.Snapshot(ctx, []string{name}); err == nil {
			t.Fatal(name)
		}
	}
	if _, err := w.Restore(ctx, s); err == nil {
		t.Fatal("accepted symlink parent")
	}
}

func TestSnapshotTrackedLargeFileInSubdir(t *testing.T) {
	repo := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	run("init", "-q")
	w, err := NewLocalWorkspace(LocalConfig{BasePath: filepath.Join(repo, "sub")})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	data := make([]byte, maxUntrackedBytes+1)
	if err = w.WriteFile(ctx, "tracked", data); err != nil {
		t.Fatal(err)
	}
	run("add", "--", "sub/tracked")
	t.Setenv("GIT_INDEX_FILE", filepath.Join(t.TempDir(), "missing"))
	s, err := w.Snapshot(ctx, []string{"tracked"})
	if err != nil || len(s.Skipped()) != 0 {
		t.Fatalf("tracked capture: %v %v", s, err)
	}
	if err = w.WriteFile(ctx, "tracked", nil); err != nil {
		t.Fatal(err)
	}
	if _, err = w.Restore(ctx, s); err != nil {
		t.Fatal(err)
	}
	if got, err := w.ReadFile(ctx, "tracked"); err != nil || !bytes.Equal(data, got) {
		t.Fatal("oversized tracked content lost")
	}
}

func TestSnapshotPartialFailureAndRetry(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires POSIX directory permissions")
	}
	ctx := context.Background()
	w := mustWorkspace(t)
	paths := []string{"a", "locked/z"}
	for _, p := range paths {
		if err := w.WriteFile(ctx, p, []byte("before")); err != nil {
			t.Fatal(err)
		}
	}
	s, err := w.Snapshot(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range paths {
		if err := w.WriteFile(ctx, p, []byte("after")); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(w.BasePath(), "locked")
	if err := os.Chmod(dir, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0755) })
	done, err := w.Restore(ctx, s)
	if err == nil || !reflect.DeepEqual(done, []string{"a"}) {
		t.Fatalf("partial: %v %v", done, err)
	}
	if b, e := w.ReadFile(ctx, "a"); e != nil || string(b) != "before" {
		t.Fatal("completed file not restored")
	}
	if b, e := w.ReadFile(ctx, "locked/z"); e != nil || string(b) != "after" {
		t.Fatal("failed path changed")
	}
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	done, err = w.Restore(ctx, s)
	if err != nil || !reflect.DeepEqual(done, []string{"locked/z"}) {
		t.Fatalf("retry: %v %v", done, err)
	}
}

func TestSnapshotModesAndHardLinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX executable bits")
	}
	ctx := context.Background()
	w := mustWorkspace(t)
	if err := w.WriteFile(ctx, "selected", []byte("original")); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(w.BasePath(), "selected")
	if err := os.Chmod(p, 0751); err != nil {
		t.Fatal(err)
	}
	s, err := w.Snapshot(ctx, []string{"selected"})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.WriteFile(ctx, "selected", []byte("edited")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(p, filepath.Join(w.BasePath(), "sibling")); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Restore(ctx, s); err != nil {
		t.Fatal(err)
	}
	if b, err := w.ReadFile(ctx, "sibling"); err != nil || string(b) != "edited" {
		t.Fatal("changed hard link")
	}
	if info, err := os.Stat(p); err != nil || info.Mode().Perm() != 0751 {
		t.Fatal("executable mode lost")
	}
}

func TestSnapshotSeparateGitDirectory(t *testing.T) {
	w := mustWorkspace(t)
	dir := w.BasePath()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, b)
		}
	}
	run("init", "-q", "--separate-git-dir", filepath.Join(dir, "admin"), ".")
	ctx := context.Background()
	if err := w.WriteFile(ctx, "tracked", nil); err != nil {
		t.Fatal(err)
	}
	run("add", "tracked")
	index := filepath.Join(dir, "admin", "index")
	before, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = w.Snapshot(ctx, []string{"admin/index"}); err == nil {
		t.Fatal("accepted relocated index")
	}
	after, err := os.ReadFile(index)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("index changed")
	}
}

func TestSnapshotNestedRepository(t *testing.T) {
	w := mustWorkspace(t)
	dir := filepath.Join(w.BasePath(), "nested")
	cmd := exec.Command("git", "init", "-q", dir)
	if b, e := cmd.CombinedOutput(); e != nil {
		t.Fatalf("%v: %s", e, b)
	}
	ctx := context.Background()
	if err := w.WriteFile(ctx, "nested/file", make([]byte, maxUntrackedBytes+1)); err != nil {
		t.Fatal(err)
	}
	cmd = exec.Command("git", "-C", dir, "add", "file")
	if b, e := cmd.CombinedOutput(); e != nil {
		t.Fatalf("%v: %s", e, b)
	}
	s, err := w.Snapshot(ctx, []string{"nested/file"})
	if err != nil || len(s.Skipped()) != 0 {
		t.Fatalf("%v %v", s, err)
	}
}
