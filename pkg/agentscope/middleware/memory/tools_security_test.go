package memory

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

// newMemoryToolkit wires the middleware's tools into a Toolkit the way an
// agent host does (middleware.New -> Tools() -> NewToolkit), so the tests
// exercise the real call path: block parsing, schema validation, Execute.
func newMemoryToolkit(t *testing.T, store MemoryStore, userID string) *tool.Toolkit {
	t.Helper()
	mw, err := New(&Config{UserID: userID, AgentID: "bot", Store: store, Mode: ModeAgentControl})
	if err != nil {
		t.Fatal(err)
	}
	return tool.NewToolkit(mw.Tools()...)
}

func memoryToolCall(t *testing.T, tk *tool.Toolkit, name, input string) *tool.ToolResponse {
	t.Helper()
	resp, err := tk.CallToolFromBlock(context.Background(), &message.ToolCallBlock{
		Type: "tool_call", ID: "call-1", Name: name, Input: input,
	})
	if err != nil {
		t.Fatalf("%s call: %v", name, err)
	}
	if resp == nil {
		t.Fatalf("%s: nil response", name)
	}
	return resp
}

// seedAliceBob stores one memory per user and returns their IDs.
func seedAliceBob(t *testing.T, store *InMemoryStore) (aliceID, bobID string) {
	t.Helper()
	ctx := context.Background()
	if err := store.Add(ctx, "alice secret plan", "alice", "bot"); err != nil {
		t.Fatal(err)
	}
	if err := store.Add(ctx, "bob private note", "bob", "bot"); err != nil {
		t.Fatal(err)
	}
	aliceMems, err := store.List(ctx, "alice")
	if err != nil || len(aliceMems) != 1 {
		t.Fatalf("alice list: %v %v", aliceMems, err)
	}
	bobMems, err := store.List(ctx, "bob")
	if err != nil || len(bobMems) != 1 {
		t.Fatalf("bob list: %v %v", bobMems, err)
	}
	return aliceMems[0].ID, bobMems[0].ID
}

// PR #322 security review: delete_memory must not delete another user's
// memory even when the model supplies its ID.
func TestDeleteMemoryToolRejectsCrossUserID(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryStore()
	aliceID, bobID := seedAliceBob(t, store)
	tk := newMemoryToolkit(t, store, "alice")

	resp := memoryToolCall(t, tk, "delete_memory", fmt.Sprintf(`{"ids":[%q]}`, bobID))
	if resp.State != message.ToolResultError {
		t.Fatalf("cross-user delete must be rejected, got %+v", resp)
	}
	text := respText(t, resp)
	if strings.Contains(text, "bob") || strings.Contains(text, "bob private note") {
		t.Fatalf("error must not reveal the other user or their memory: %q", text)
	}

	bobMems, err := store.List(ctx, "bob")
	if err != nil || len(bobMems) != 1 || bobMems[0].ID != bobID || bobMems[0].Text != "bob private note" {
		t.Fatalf("bob's memory must be unchanged: %v %v", bobMems, err)
	}
	aliceMems, err := store.List(ctx, "alice")
	if err != nil || len(aliceMems) != 1 || aliceMems[0].ID != aliceID {
		t.Fatalf("alice's memory must be unchanged: %v %v", aliceMems, err)
	}
}

// PR #322 security review: edit_memory must not rewrite another user's memory.
func TestEditMemoryToolRejectsCrossUserID(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryStore()
	aliceID, bobID := seedAliceBob(t, store)
	tk := newMemoryToolkit(t, store, "alice")

	resp := memoryToolCall(t, tk, "edit_memory", fmt.Sprintf(`{"id":%q,"content":"hacked"}`, bobID))
	if resp.State != message.ToolResultError {
		t.Fatalf("cross-user edit must be rejected, got %+v", resp)
	}
	text := respText(t, resp)
	if strings.Contains(text, "bob") || strings.Contains(text, "bob private note") {
		t.Fatalf("error must not reveal the other user or their memory: %q", text)
	}

	bobMems, err := store.List(ctx, "bob")
	if err != nil || len(bobMems) != 1 || bobMems[0].Text != "bob private note" {
		t.Fatalf("bob's memory must be unchanged: %v %v", bobMems, err)
	}
	aliceMems, err := store.List(ctx, "alice")
	if err != nil || len(aliceMems) != 1 || aliceMems[0].ID != aliceID || aliceMems[0].Text != "alice secret plan" {
		t.Fatalf("alice's memory must be unchanged: %v %v", aliceMems, err)
	}
}

// A mixed batch stops at the cross-user ID, reports what it already deleted,
// and leaves the other user's memory intact.
func TestDeleteMemoryBatchStopsAtCrossUserID(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryStore()
	aliceID, bobID := seedAliceBob(t, store)
	tk := newMemoryToolkit(t, store, "alice")

	resp := memoryToolCall(t, tk, "delete_memory", fmt.Sprintf(`{"ids":[%q,%q]}`, aliceID, bobID))
	if resp.State != message.ToolResultError {
		t.Fatalf("batch containing a cross-user ID must error, got %+v", resp)
	}
	if text := respText(t, resp); !strings.Contains(text, aliceID) || !strings.Contains(text, "already deleted") {
		t.Fatalf("error must report the already-deleted own memory: %q", text)
	}
	bobMems, err := store.List(ctx, "bob")
	if err != nil || len(bobMems) != 1 || bobMems[0].Text != "bob private note" {
		t.Fatalf("bob's memory must be unchanged: %v %v", bobMems, err)
	}
	aliceMems, err := store.List(ctx, "alice")
	if err != nil || len(aliceMems) != 0 {
		t.Fatalf("alice's own memory should be deleted: %v %v", aliceMems, err)
	}
}

// PR #322 review: a batch that fails mid-way must report completed and
// unattempted targets so the model can retry the remainder.
func TestDeleteMemoryBatchReportsPartialProgress(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryStore()
	if err := store.Add(ctx, "first fact", "alice", "bot"); err != nil {
		t.Fatal(err)
	}
	if err := store.Add(ctx, "second fact", "alice", "bot"); err != nil {
		t.Fatal(err)
	}
	mems, err := store.List(ctx, "alice")
	if err != nil || len(mems) != 2 {
		t.Fatalf("list: %v %v", mems, err)
	}
	first, second := mems[0].ID, mems[1].ID
	tk := newMemoryToolkit(t, store, "alice")

	resp := memoryToolCall(t, tk, "delete_memory", fmt.Sprintf(`{"ids":[%q,"missing",%q]}`, first, second))
	if resp.State != message.ToolResultError {
		t.Fatalf("batch with a missing ID must error, got %+v", resp)
	}
	text := respText(t, resp)
	if !strings.Contains(text, "already deleted") || !strings.Contains(text, first) {
		t.Fatalf("error must report the already-deleted %s: %q", first, text)
	}
	if !strings.Contains(text, "not attempted") || !strings.Contains(text, second) {
		t.Fatalf("error must report the unattempted %s: %q", second, text)
	}

	remaining, err := store.List(ctx, "alice")
	if err != nil || len(remaining) != 1 || remaining[0].ID != second {
		t.Fatalf("only the first memory should be deleted: %v %v", remaining, err)
	}

	// Retrying the reported remainder succeeds.
	resp = memoryToolCall(t, tk, "delete_memory", fmt.Sprintf(`{"ids":[%q]}`, second))
	if resp.State != message.ToolResultSuccess {
		t.Fatalf("retry of the remainder must succeed, got %+v", resp)
	}
	remaining, err = store.List(ctx, "alice")
	if err != nil || len(remaining) != 0 {
		t.Fatalf("store should be empty after retry: %v %v", remaining, err)
	}
}

// PR #322 review: empty IDs are rejected before anything is deleted, never
// reported as a successful "Deleted 0".
func TestDeleteMemoryRejectsEmptyIDsBeforeDeleting(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryStore()
	if err := store.Add(ctx, "keep me", "alice", "bot"); err != nil {
		t.Fatal(err)
	}
	mems, err := store.List(ctx, "alice")
	if err != nil || len(mems) != 1 {
		t.Fatalf("list: %v %v", mems, err)
	}
	id := mems[0].ID
	tk := newMemoryToolkit(t, store, "alice")

	for _, input := range []string{
		`{"ids":[""]}`,
		fmt.Sprintf(`{"ids":[%q,""]}`, id),
		fmt.Sprintf(`{"ids":["",%q]}`, id),
	} {
		resp := memoryToolCall(t, tk, "delete_memory", input)
		if resp.State != message.ToolResultError {
			t.Fatalf("input %s must error, got %+v", input, resp)
		}
		remaining, err := store.List(ctx, "alice")
		if err != nil || len(remaining) != 1 || remaining[0].ID != id || remaining[0].Text != "keep me" {
			t.Fatalf("input %s must not delete anything: %v %v", input, remaining, err)
		}
	}
}

// Duplicate IDs in one batch are collapsed: no spurious not-found failure on
// the second occurrence, and the rest of the batch still runs.
func TestDeleteMemoryBatchDeduplicatesIDs(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryStore()
	if err := store.Add(ctx, "first fact", "alice", "bot"); err != nil {
		t.Fatal(err)
	}
	if err := store.Add(ctx, "second fact", "alice", "bot"); err != nil {
		t.Fatal(err)
	}
	mems, err := store.List(ctx, "alice")
	if err != nil || len(mems) != 2 {
		t.Fatalf("list: %v %v", mems, err)
	}
	first, second := mems[0].ID, mems[1].ID
	tk := newMemoryToolkit(t, store, "alice")

	resp := memoryToolCall(t, tk, "delete_memory", fmt.Sprintf(`{"ids":[%q,%q,%q]}`, first, first, second))
	if resp.State != message.ToolResultSuccess {
		t.Fatalf("duplicate-ID batch must succeed, got %+v", resp)
	}
	if text := respText(t, resp); !strings.Contains(text, "Deleted 2") {
		t.Fatalf("duplicate IDs must count once, got %q", text)
	}
	remaining, err := store.List(ctx, "alice")
	if err != nil || len(remaining) != 0 {
		t.Fatalf("both memories should be deleted: %v %v", remaining, err)
	}
}

// listErrorStore fails List so ownership cannot be verified; Delete/Update
// record calls to prove the tools fail closed without touching the backend.
type listErrorStore struct {
	fakeMemoryStore
	listErr     error
	deleteCalls int
	updateCalls int
}

func (s *listErrorStore) List(context.Context, string) ([]Memory, error) {
	return nil, s.listErr
}

func (s *listErrorStore) Delete(ctx context.Context, id string) error {
	s.deleteCalls++
	return s.fakeMemoryStore.Delete(ctx, id)
}

func (s *listErrorStore) Update(_ context.Context, id, text string) error {
	s.updateCalls++
	s.mems[id] = Memory{ID: id, Text: text, UserID: "u"}
	return nil
}

func TestMemoryToolsFailClosedOnListError(t *testing.T) {
	for _, tc := range []struct {
		name    string
		listErr error
		wantMsg string
	}{
		{"transport", errors.New("backend unavailable"), "failed to"},
		{"unsupported", ErrStoreUnsupported, "does not support"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &listErrorStore{
				fakeMemoryStore: fakeMemoryStore{mems: map[string]Memory{"a": {ID: "a", Text: "alpha", UserID: "u"}}},
				listErr:         tc.listErr,
			}
			tk := newMemoryToolkit(t, s, "u")
			resp := memoryToolCall(t, tk, "delete_memory", `{"ids":["a"]}`)
			if resp.State != message.ToolResultError || !strings.Contains(respText(t, resp), tc.wantMsg) {
				t.Fatalf("delete must fail closed with %q, got %+v", tc.wantMsg, resp)
			}
			resp = memoryToolCall(t, tk, "edit_memory", `{"id":"a","content":"beta"}`)
			if resp.State != message.ToolResultError || !strings.Contains(respText(t, resp), tc.wantMsg) {
				t.Fatalf("edit must fail closed with %q, got %+v", tc.wantMsg, resp)
			}
			if s.deleteCalls != 0 || s.updateCalls != 0 {
				t.Fatalf("no mutation may be attempted when ownership is unverified: delete=%d update=%d", s.deleteCalls, s.updateCalls)
			}
			if s.mems["a"].Text != "alpha" {
				t.Fatalf("memory must be unchanged: %+v", s.mems["a"])
			}
		})
	}
}
