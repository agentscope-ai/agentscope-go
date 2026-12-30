package workflow

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"
)

func sampleRun(id string) *Run {
	return &Run{
		ID:     id,
		Script: `fanout("t", ["a"]);`,
		Status: RunCompleted,
		Steps: []StepCheckpoint{{
			Step:   0,
			Func:   "fanout",
			Args:   json.RawMessage(`["t",["a"]]`),
			Result: json.RawMessage(`[{"name":"a"}]`),
		}},
		Result:    json.RawMessage(`"done"`),
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}
}

func TestMemoryStoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	run := sampleRun("r1")
	if err := store.Save(ctx, run); err != nil {
		t.Fatal(err)
	}
	// Mutating the original must not affect the stored copy.
	run.Status = RunFailed
	loaded, err := store.Load(ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Status != RunCompleted {
		t.Fatalf("store did not isolate the saved run: %s", loaded.Status)
	}
	ids, err := store.List(ctx)
	if err != nil || len(ids) != 1 || ids[0] != "r1" {
		t.Fatalf("List = %v, %v", ids, err)
	}
	if err := store.Delete(ctx, "r1"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load(ctx, "r1"); err == nil {
		t.Fatal("expected load after delete to fail")
	}
}

func TestFileStorePersistsAcrossInstances(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(ctx, sampleRun("r1")); err != nil {
		t.Fatal(err)
	}

	// A new FileStore over the same dir simulates a process restart.
	reopened, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := reopened.Load(ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Status != RunCompleted || string(loaded.Result) != `"done"` || len(loaded.Steps) != 1 {
		t.Fatalf("reloaded run = %+v", loaded)
	}
	ids, err := reopened.List(ctx)
	if err != nil || len(ids) != 1 || ids[0] != "r1" {
		t.Fatalf("List = %v, %v", ids, err)
	}
	if _, err := reopened.Load(ctx, "missing"); err == nil {
		t.Fatal("expected missing run to fail")
	}
}

func TestFileStoreRejectsUnsafeIDs(t *testing.T) {
	store, err := NewFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"", "../escape", "a/b", `a\b`} {
		if err := store.Save(context.Background(), &Run{ID: id}); err == nil {
			t.Fatalf("expected unsafe ID %q to be rejected", id)
		}
	}
}

func TestFileStoreNoTempFilesLeft(t *testing.T) {
	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(context.Background(), sampleRun("r1")); err != nil {
		t.Fatal(err)
	}
	matches, err := filepath.Glob(filepath.Join(dir, ".run-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Fatalf("temp files left behind: %v", matches)
	}
}
