package workspace

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestSnapshotRestoreRecreatesParents(t *testing.T) {
	w := mustWorkspace(t)
	ctx := context.Background()
	for _, name := range []string{"a-existing.txt", "old/nested/report.txt"} {
		if err := w.WriteFile(ctx, name, []byte("before")); err != nil {
			t.Fatal(err)
		}
	}
	names := []string{"a-existing.txt", "old/nested/report.txt", "z-new/new-file.txt"}
	snapshot, err := w.Snapshot(ctx, names)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.WriteFile(ctx, "a-existing.txt", []byte("after")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"old/nested/report.txt", "old/nested", "old"} {
		if err := os.Remove(filepath.Join(w.BasePath(), name)); err != nil {
			t.Fatal(err)
		}
	}
	expectedDiff := []FileChange{{"a-existing.txt", "modified"}, {"old/nested/report.txt", "deleted"}}
	diff, err := w.Diff(ctx, snapshot)
	if err != nil || !reflect.DeepEqual(diff, expectedDiff) {
		t.Fatalf("Diff: %+v, %v", diff, err)
	}
	conflict := filepath.Join(w.BasePath(), names[2])
	if err := os.MkdirAll(conflict, 0755); err != nil {
		t.Fatal(err)
	}
	if done, err := w.Restore(ctx, snapshot); err == nil || len(done) != 0 {
		t.Fatalf("invalid plan: done=%v, err=%v", done, err)
	}
	if _, err := os.Stat(filepath.Join(w.BasePath(), "old")); !os.IsNotExist(err) {
		t.Fatalf("preflight created a parent: %v", err)
	}
	if err := os.Remove(conflict); err != nil {
		t.Fatal(err)
	}
	if err := w.WriteFile(ctx, names[2], []byte("new")); err != nil {
		t.Fatal(err)
	}
	if done, err := w.Restore(ctx, snapshot); err != nil || !reflect.DeepEqual(done, names) {
		t.Fatalf("Restore: done=%v, err=%v", done, err)
	}
	for _, name := range []string{"a-existing.txt", "old/nested/report.txt"} {
		got, err := w.ReadFile(ctx, name)
		if err != nil || string(got) != "before" {
			t.Errorf("%s after restore: %q, %v", name, got, err)
		}
	}
	if _, err := os.Stat(conflict); !os.IsNotExist(err) {
		t.Fatalf("selected new file remains: %v", err)
	}
	if dir, err := os.Stat(filepath.Dir(conflict)); err != nil || !dir.IsDir() {
		t.Fatalf("unselected parent directory did not survive: %v", err)
	}
}

func TestSnapshotTracksAlternateCaseOnInsensitiveFilesystem(t *testing.T) {
	for _, indexed := range []string{"Folder/Large.bin", "Étage/Équipement.bin"} {
		t.Run(indexed, func(t *testing.T) { testSnapshotAlternateCase(t, indexed) })
	}
}

func testSnapshotAlternateCase(t *testing.T, indexed string) {
	w := mustWorkspace(t)
	ctx := context.Background()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = w.BasePath()
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
		return string(output)
	}
	run("init", "-q")
	content := bytes.Repeat([]byte("x"), maxUntrackedBytes+1)
	lower := strings.ToLower(indexed)
	dir := filepath.ToSlash(filepath.Dir(indexed))
	lowerDir := strings.ToLower(dir)
	if err := w.WriteFile(ctx, indexed, content); err != nil {
		t.Fatal(err)
	}
	original, err := os.Stat(filepath.Join(w.BasePath(), indexed))
	if err != nil {
		t.Fatal(err)
	}
	alternate, err := os.Stat(filepath.Join(w.BasePath(), lower))
	if os.IsNotExist(err) {
		t.Skip("requires case-insensitive filesystem")
	}
	if err != nil || !os.SameFile(original, alternate) {
		t.Fatalf("alternate spelling does not identify existing file: %v", err)
	}
	run("add", "--", indexed)
	if err := w.WriteFile(ctx, "Untracked.bin", content); err != nil {
		t.Fatal(err)
	}
	check := func(t *testing.T) {
		t.Helper()
		snapshot, err := w.Snapshot(ctx, []string{lower, "untracked.bin"})
		if err != nil {
			t.Fatal(err)
		}
		if got := snapshot.Skipped(); !reflect.DeepEqual(got, []string{"untracked.bin"}) {
			t.Fatalf("Skipped: %v, index=%q", got, run("ls-files"))
		}
		if err := os.WriteFile(filepath.Join(w.BasePath(), lower), []byte("edited"), 0644); err != nil {
			t.Fatal(err)
		}
		if done, err := w.Restore(ctx, snapshot); err != nil || !reflect.DeepEqual(done, []string{lower}) {
			t.Fatalf("Restore: done=%v, err=%v", done, err)
		}
		if got, err := w.ReadFile(ctx, lower); err != nil || !bytes.Equal(got, content) {
			t.Fatalf("tracked content lost: %v", err)
		}
	}
	t.Run("caller alias", check)
	for _, rename := range [][2]string{
		{indexed, dir + "/renaming"},
		{dir + "/renaming", dir + "/" + filepath.Base(lower)},
		{dir, "renaming"},
		{"renaming", lowerDir},
	} {
		if err := os.Rename(filepath.Join(w.BasePath(), rename[0]), filepath.Join(w.BasePath(), rename[1])); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("working tree case-only rename", check)
}

func TestSnapshotAcceptsDistinctCaseVariants(t *testing.T) {
	w := mustWorkspace(t)
	ctx := context.Background()
	first, err := os.OpenFile(filepath.Join(w.BasePath(), "Note"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := os.OpenFile(filepath.Join(w.BasePath(), "note"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if os.IsExist(err) {
		t.Skip("requires case-sensitive filesystem")
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	names := []string{"Note", "note"}
	snapshot, err := w.Snapshot(ctx, names)
	if err != nil {
		t.Fatalf("cannot select both distinct regular files: %v", err)
	}
	for _, name := range names {
		if err := os.Remove(filepath.Join(w.BasePath(), name)); err != nil {
			t.Fatal(err)
		}
	}
	if done, err := w.Restore(ctx, snapshot); err != nil || !reflect.DeepEqual(done, names) {
		t.Fatalf("Restore: done=%v, err=%v", done, err)
	}
}

func TestSnapshotOrdinaryDirectoryWithGitLikeFiles(t *testing.T) {
	w := mustWorkspace(t)
	ctx := context.Background()
	for _, name := range []string{"notes/HEAD", "notes/commondir", "notes/data.txt"} {
		if err := w.WriteFile(ctx, name, []byte("ordinary text")); err != nil {
			t.Fatal(err)
		}
	}
	snap, err := w.Snapshot(ctx, []string{"notes/data.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.WriteFile(ctx, "notes/data.txt", []byte("changed data")); err != nil {
		t.Fatal(err)
	}
	if done, err := w.Restore(ctx, snap); err != nil || len(done) != 1 {
		t.Fatalf("restore in ordinary directory: %v, %v", done, err)
	}
	if got, err := w.ReadFile(ctx, "notes/data.txt"); err != nil || string(got) != "ordinary text" {
		t.Fatalf("restored data: %q, %v", got, err)
	}
}

func TestSnapshotRejectsLinkedWorktreeMetadata(t *testing.T) {
	base := t.TempDir()
	run := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run(base, "init", "-q")
	run(base, "-c", "core.hooksPath="+t.TempDir(), "-c", "user.name=Test", "-c", "user.email=test@example.test",
		"commit", "-q", "--allow-empty", "--no-gpg-sign", "-m", "initial")
	linked := filepath.Join(t.TempDir(), "linked")
	run(base, "worktree", "add", "-q", "--detach", linked)
	gitDir := run(linked, "rev-parse", "--absolute-git-dir")
	if err := rejectGitDirectory(os.DirFS(gitDir)); !errors.Is(err, ErrPathEscape) {
		t.Fatalf("linked Git admin directory not protected: %v", err)
	}
}

func TestSnapshotRejectsMissingCaseAliasesOnInsensitiveFS(t *testing.T) {
	if runtime.GOOS != "windows" && runtime.GOOS != "darwin" {
		t.Skip("missing-name folding is implemented on Windows and macOS")
	}
	w := mustWorkspace(t)
	ctx := context.Background()
	if err := w.WriteFile(ctx, "CaseProbe", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(w.BasePath(), "caseprobe")); os.IsNotExist(err) {
		t.Skip("requires a case-insensitive filesystem")
	} else if err != nil {
		t.Fatal(err)
	}
	for _, paths := range [][]string{
		{"Report.txt", "report.txt"},
		{"SubDir/Report.txt", "subdir/report.txt"},
		{"Report", "report/child.txt"},
	} {
		if _, err := w.Snapshot(ctx, paths); err == nil {
			t.Errorf("saved ambiguous paths %v", paths)
		}
	}
	snap, err := w.Snapshot(ctx, []string{"SubDir/one.txt", "subdir/two.txt"})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"SubDir/one.txt", "SubDir/two.txt"} {
		if err := w.WriteFile(ctx, name, []byte("new")); err != nil {
			t.Fatal(err)
		}
	}
	if done, err := w.Restore(ctx, snap); err != nil || len(done) != 2 {
		t.Fatalf("restore distinct files under aliased parent: %v, %v", done, err)
	}
}

func TestSnapshotPreservesMissingCaseVariantsOnSensitiveFS(t *testing.T) {
	w := mustWorkspace(t)
	ctx := context.Background()
	if err := w.WriteFile(ctx, "CaseProbe", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(w.BasePath(), "caseprobe")); err == nil {
		t.Skip("requires a case-sensitive filesystem")
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}

	paths := []string{"Report.txt", "report.txt"}
	snapshot, err := w.Snapshot(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range paths {
		if err := w.WriteFile(ctx, name, []byte(name)); err != nil {
			t.Fatal(err)
		}
	}
	want := []FileChange{{"Report.txt", "added"}, {"report.txt", "added"}}
	if got, err := w.Diff(ctx, snapshot); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("Diff: %v, %v", got, err)
	}
	if done, err := w.Restore(ctx, snapshot); err != nil || !reflect.DeepEqual(done, paths) {
		t.Fatalf("Restore: %v, %v", done, err)
	}
	for _, name := range paths {
		if _, err := os.Stat(filepath.Join(w.BasePath(), name)); !os.IsNotExist(err) {
			t.Fatalf("%s remains after restore: %v", name, err)
		}
	}
}
