package memory

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/permission"
)

func TestEditMemoryTool(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryStore()
	if err := store.Add(ctx, "user likes Java", "u", "a"); err != nil {
		t.Fatal(err)
	}
	mems, err := store.List(ctx, "u")
	if err != nil || len(mems) != 1 {
		t.Fatalf("list: %v %v", mems, err)
	}
	id := mems[0].ID

	tl := newEditMemoryTool(store, "u")
	resp, err := tl.Execute(ctx, map[string]any{"id": id, "content": "user likes Go"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.State != message.ToolResultSuccess {
		t.Fatalf("edit should succeed: %+v", resp)
	}
	mems, _ = store.List(ctx, "u")
	if len(mems) != 1 || mems[0].Text != "user likes Go" || mems[0].ID != id {
		t.Fatalf("edit must replace text and keep ID, got %+v", mems)
	}
}

func TestEditMemoryToolNotFound(t *testing.T) {
	tl := newEditMemoryTool(NewInMemoryStore(), "u")
	resp, err := tl.Execute(context.Background(), map[string]any{"id": "missing", "content": "x"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.State != message.ToolResultError {
		t.Fatalf("editing a missing ID must error: %+v", resp)
	}
}

// The capability check precedes ownership: a backend without MemoryUpdater
// reports "does not support editing" even for an ID the user does not own,
// without consulting List.
func TestEditMemoryToolCapabilityCheckedBeforeOwnership(t *testing.T) {
	tl := newEditMemoryTool(&fakeMemoryStore{}, "u")
	resp, err := tl.Execute(context.Background(), map[string]any{"id": "missing", "content": "x"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.State != message.ToolResultError || !strings.Contains(respText(t, resp), "does not support editing") {
		t.Fatalf("capability error must win over ownership, got %+v", resp)
	}
}

func TestEditMemoryToolRequiresFields(t *testing.T) {
	tl := newEditMemoryTool(NewInMemoryStore(), "u")
	for _, input := range []map[string]any{
		{"content": "x"},
		{"id": "mem_1"},
		{"id": "mem_1", "content": "   "},
	} {
		resp, err := tl.Execute(context.Background(), input)
		if err != nil {
			t.Fatal(err)
		}
		if resp.State != message.ToolResultError {
			t.Fatalf("input %v must error: %+v", input, resp)
		}
	}
}

func TestEditMemoryToolUnsupportedBackend(t *testing.T) {
	// fakeMemoryStore implements MemoryStore but not MemoryUpdater.
	tl := newEditMemoryTool(&fakeMemoryStore{mems: map[string]Memory{"a": {ID: "a", Text: "alpha", UserID: "u"}}}, "u")
	resp, err := tl.Execute(context.Background(), map[string]any{"id": "a", "content": "beta"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.State != message.ToolResultError {
		t.Fatalf("unsupported backend must error: %+v", resp)
	}
	if !strings.Contains(respText(t, resp), "does not support editing") {
		t.Fatalf("error must explain unsupported editing, got %q", respText(t, resp))
	}
}

func TestInMemoryStoreUpdateEmptyText(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryStore()
	_ = store.Add(ctx, "text", "u", "a")
	mems, _ := store.List(ctx, "u")
	if err := store.Update(ctx, mems[0].ID, ""); err == nil {
		t.Fatal("empty text must error")
	}
}

func TestFileStoreUpdatePersists(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Add(ctx, "old fact", "u", "a"); err != nil {
		t.Fatal(err)
	}
	mems, _ := s.List(ctx, "u")
	id := mems[0].ID
	if err := s.Update(ctx, id, "new fact"); err != nil {
		t.Fatal(err)
	}
	// A fresh instance on the same directory must observe the edit.
	s2, err := NewFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	mems2, _ := s2.List(ctx, "u")
	if len(mems2) != 1 || mems2[0].Text != "new fact" || mems2[0].ID != id {
		t.Fatalf("edit must persist with ID kept, got %+v", mems2)
	}
}

func TestMem0StoreUpdate(t *testing.T) {
	var gotMethod, gotPath, gotBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		var body mem0UpdateRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		gotBody = body.Text
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	store := newTestMem0Store(t, server.URL)
	if err := store.Update(context.Background(), "mem-123", "corrected text"); err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodPut {
		t.Errorf("expected PUT, got %s", gotMethod)
	}
	if !strings.HasSuffix(gotPath, "/memories/mem-123") {
		t.Errorf("expected /memories/mem-123 path, got %s", gotPath)
	}
	if gotBody != "corrected text" {
		t.Errorf("expected text body, got %q", gotBody)
	}
}

func TestEditMemoryToolCheckPermissions(t *testing.T) {
	d := newEditMemoryTool(NewInMemoryStore(), "u").CheckPermissions(nil, nil)
	if d.Behavior != permission.BehaviorAllow {
		t.Fatalf("edit_memory must be auto-allowed, got %v", d.Behavior)
	}
}

func TestDeleteMemoryToolCheckPermissions(t *testing.T) {
	d := newDeleteMemoryTool(NewInMemoryStore(), "u").CheckPermissions(nil, nil)
	if d.Behavior != permission.BehaviorAllow {
		t.Fatalf("delete_memory must be auto-allowed, got %v", d.Behavior)
	}
}

// unsupportedUpdaterStore implements MemoryUpdater but refuses edits, exercising
// the errors.Is(ErrStoreUnsupported) branch (distinct from a backend that does
// not implement MemoryUpdater at all).
type unsupportedUpdaterStore struct{ fakeMemoryStore }

func (s *unsupportedUpdaterStore) Update(context.Context, string, string) error {
	return ErrStoreUnsupported
}

func TestEditMemoryToolUpdaterUnsupported(t *testing.T) {
	tl := newEditMemoryTool(&unsupportedUpdaterStore{fakeMemoryStore{mems: map[string]Memory{"a": {ID: "a", Text: "alpha", UserID: "u"}}}}, "u")
	resp, err := tl.Execute(context.Background(), map[string]any{"id": "a", "content": "beta"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.State != message.ToolResultError || !strings.Contains(respText(t, resp), "does not support editing") {
		t.Fatalf("unsupported updater must error clearly: %+v", resp)
	}
}

func TestInMemoryStoreUpdateNotFound(t *testing.T) {
	if err := NewInMemoryStore().Update(context.Background(), "missing", "x"); err == nil {
		t.Fatal("updating a missing ID must error")
	}
}

// updaterErrorStore implements MemoryUpdater but fails with a transport error,
// exercising the generic edit-failure branch after ownership passes.
type updaterErrorStore struct{ fakeMemoryStore }

func (s *updaterErrorStore) Update(context.Context, string, string) error {
	return errors.New("write failed")
}

func TestEditMemoryToolUpdateError(t *testing.T) {
	s := &updaterErrorStore{fakeMemoryStore{mems: map[string]Memory{"a": {ID: "a", Text: "alpha", UserID: "u"}}}}
	resp, err := newEditMemoryTool(s, "u").Execute(context.Background(), map[string]any{"id": "a", "content": "beta"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.State != message.ToolResultError || !strings.Contains(respText(t, resp), "failed to edit memory") {
		t.Fatalf("update failure must surface, got %+v", resp)
	}
	if s.mems["a"].Text != "alpha" {
		t.Fatalf("memory must be unchanged after a failed update: %+v", s.mems["a"])
	}
}

func TestFileStoreUpdateNotFound(t *testing.T) {
	s, err := NewFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Update(context.Background(), "missing", "x"); err == nil {
		t.Fatal("updating a missing ID must error")
	}
}

func TestFileStoreUpdateEmptyText(t *testing.T) {
	s, err := NewFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Update(context.Background(), "mem_1", ""); err == nil {
		t.Fatal("empty text must error")
	}
}

func TestMem0StoreUpdateEmptyText(t *testing.T) {
	store := newTestMem0Store(t, "http://unused")
	if err := store.Update(context.Background(), "mem-1", ""); err == nil {
		t.Fatal("empty text must error")
	}
}

func TestMem0StoreUpdateError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	store := newTestMem0Store(t, server.URL)
	if err := store.Update(context.Background(), "mem-1", "x"); err == nil {
		t.Fatal("a server error must surface")
	}
}
