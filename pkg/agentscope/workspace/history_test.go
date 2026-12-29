package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
)

func TestFileHistoryCaptureRestore(t *testing.T) {
	w := mustWorkspace(t)
	ctx := context.Background()
	h := NewFileHistory(w)

	if err := w.WriteFile(ctx, "code.txt", []byte("original")); err != nil {
		t.Fatal(err)
	}
	// Pre-edit shadow snapshot captures content and the absence of "new.txt".
	if err := h.Capture(ctx, "cp1", []string{"code.txt", "new.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := w.WriteFile(ctx, "code.txt", []byte("edited")); err != nil {
		t.Fatal(err)
	}
	if err := w.WriteFile(ctx, "new.txt", []byte("created")); err != nil {
		t.Fatal(err)
	}
	changed, err := h.Restore(ctx, "cp1")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(changed, []string{"code.txt", "new.txt"}) {
		t.Fatalf("changed = %v", changed)
	}
	got, err := w.ReadFile(ctx, "code.txt")
	if err != nil || string(got) != "original" {
		t.Fatalf("code.txt = %q, %v; want original", got, err)
	}
	if _, err := os.Stat(filepath.Join(w.BasePath(), "new.txt")); !os.IsNotExist(err) {
		t.Fatalf("new.txt should be removed, stat err = %v", err)
	}
}

func TestFileHistoryDiff(t *testing.T) {
	w := mustWorkspace(t)
	ctx := context.Background()
	h := NewFileHistory(w)
	if err := w.WriteFile(ctx, "a.txt", []byte("v1")); err != nil {
		t.Fatal(err)
	}
	if err := h.Capture(ctx, "cp", []string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := w.WriteFile(ctx, "a.txt", []byte("v2")); err != nil {
		t.Fatal(err)
	}
	changes, err := h.Diff(ctx, "cp")
	if err != nil || !reflect.DeepEqual(changes, []FileChange{{Path: "a.txt", Kind: "modified"}}) {
		t.Fatalf("diff = %v, %v", changes, err)
	}
}

func TestFileHistoryEvictionBound(t *testing.T) {
	w := mustWorkspace(t)
	ctx := context.Background()
	h := NewFileHistory(w, WithMaxSnapshots(2))
	if err := w.WriteFile(ctx, "f.txt", []byte("x")); err != nil {
		t.Fatal(err)
	}
	for _, label := range []string{"a", "b", "c"} {
		if err := h.Capture(ctx, label, []string{"f.txt"}); err != nil {
			t.Fatal(err)
		}
	}
	if h.Len() != 2 {
		t.Fatalf("Len = %d, want 2", h.Len())
	}
	if h.Has("a") {
		t.Fatal("oldest label a should be evicted")
	}
	if !reflect.DeepEqual(h.Labels(), []string{"b", "c"}) {
		t.Fatalf("Labels = %v", h.Labels())
	}
	if _, err := h.Restore(ctx, "a"); !errors.Is(err, ErrSnapshotNotFound) {
		t.Fatalf("evicted restore err = %v", err)
	}
}

func TestFileHistoryRecaptureAndDrop(t *testing.T) {
	w := mustWorkspace(t)
	ctx := context.Background()
	h := NewFileHistory(w)
	if err := w.WriteFile(ctx, "f.txt", []byte("v1")); err != nil {
		t.Fatal(err)
	}
	if err := h.Capture(ctx, "cp", []string{"f.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := w.WriteFile(ctx, "f.txt", []byte("v2")); err != nil {
		t.Fatal(err)
	}
	// Re-capture replaces the snapshot for the same label (no new slot).
	if err := h.Capture(ctx, "cp", []string{"f.txt"}); err != nil {
		t.Fatal(err)
	}
	if h.Len() != 1 {
		t.Fatalf("Len after recapture = %d, want 1", h.Len())
	}
	if err := w.WriteFile(ctx, "f.txt", []byte("v3")); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Restore(ctx, "cp"); err != nil {
		t.Fatal(err)
	}
	got, _ := w.ReadFile(ctx, "f.txt")
	if string(got) != "v2" {
		t.Fatalf("after recapture restore = %q, want v2", got)
	}
	h.Drop("cp")
	if h.Has("cp") || h.Len() != 0 {
		t.Fatal("Drop did not remove label")
	}
	h.Drop("missing") // no-op
}

func TestFileHistoryErrors(t *testing.T) {
	w := mustWorkspace(t)
	ctx := context.Background()
	h := NewFileHistory(w)
	if err := h.Capture(ctx, "", []string{"f"}); err == nil {
		t.Fatal("empty label should fail")
	}
	if _, err := h.Restore(ctx, "nope"); !errors.Is(err, ErrSnapshotNotFound) {
		t.Fatalf("restore unknown err = %v", err)
	}
	if _, err := h.Diff(ctx, "nope"); !errors.Is(err, ErrSnapshotNotFound) {
		t.Fatalf("diff unknown err = %v", err)
	}
	// Invalid path surfaces the Snapshotter error.
	if err := h.Capture(ctx, "bad", []string{"../escape"}); err == nil {
		t.Fatal("path escape should fail")
	}
}

func TestFileHistoryConcurrent(t *testing.T) {
	w := mustWorkspace(t)
	ctx := context.Background()
	h := NewFileHistory(w, WithMaxSnapshots(100))
	if err := w.WriteFile(ctx, "shared.txt", []byte("base")); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			label := string(rune('a' + n))
			if err := h.Capture(ctx, label, []string{"shared.txt"}); err != nil {
				t.Errorf("Capture(%q): %v", label, err)
			}
			_, _ = h.Diff(ctx, label)
			_, _ = h.Restore(ctx, label)
		}(i)
	}
	wg.Wait()
	if h.Len() != 20 {
		t.Fatalf("Len = %d, want 20", h.Len())
	}
}
