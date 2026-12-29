package memory

import (
	"context"
	"strings"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

type fakeMemoryStore struct {
	mems        map[string]Memory
	unsupported bool
}

func (s *fakeMemoryStore) Search(_ context.Context, query string, _ string, _ *SearchOptions) ([]Memory, error) {
	var out []Memory
	for _, m := range s.mems {
		if strings.Contains(m.Text, query) {
			out = append(out, m)
		}
	}
	return out, nil
}

func (s *fakeMemoryStore) Add(_ context.Context, text, userID, agentID string) error {
	if s.mems == nil {
		s.mems = make(map[string]Memory)
	}
	id := "id-" + text
	s.mems[id] = Memory{ID: id, Text: text, UserID: userID, AgentID: agentID}
	return nil
}

func (s *fakeMemoryStore) List(_ context.Context, _ string) ([]Memory, error) {
	var out []Memory
	for _, m := range s.mems {
		out = append(out, m)
	}
	return out, nil
}

func (s *fakeMemoryStore) Delete(_ context.Context, id string) error {
	if s.unsupported {
		return ErrStoreUnsupported
	}
	delete(s.mems, id)
	return nil
}

func TestDeleteMemoryTool(t *testing.T) {
	ctx := context.Background()
	s := &fakeMemoryStore{mems: map[string]Memory{
		"a": {ID: "a", Text: "alpha", UserID: "u"},
		"b": {ID: "b", Text: "beta", UserID: "u"},
	}}
	tl := newDeleteMemoryTool(s, "u")
	resp, err := tl.Execute(ctx, map[string]any{"ids": []any{"a"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.mems) != 1 || s.mems["b"].ID != "b" {
		t.Fatalf("delete did not remove only a: %+v", s.mems)
	}
	if resp == nil {
		t.Fatal("nil response")
	}
}

func TestDeleteMemoryToolMissingIDs(t *testing.T) {
	ctx := context.Background()
	tl := newDeleteMemoryTool(&fakeMemoryStore{}, "u")
	for _, input := range []map[string]any{
		{},
		{"ids": []any{}},
		{"ids": "not-an-array"},
		{"ids": []any{""}},
		{"ids": []any{"a", ""}},
		{"ids": []any{42}},
	} {
		resp, err := tl.Execute(ctx, input)
		if err != nil {
			t.Fatal(err)
		}
		if resp == nil || resp.State != message.ToolResultError {
			t.Fatalf("input %v: expected an error response, got %+v", input, resp)
		}
	}
}

func TestDeleteMemoryToolUnsupported(t *testing.T) {
	ctx := context.Background()
	tl := newDeleteMemoryTool(&fakeMemoryStore{
		mems:        map[string]Memory{"a": {ID: "a", Text: "alpha", UserID: "u"}},
		unsupported: true,
	}, "u")
	resp, err := tl.Execute(ctx, map[string]any{"ids": []any{"a"}})
	if err != nil {
		t.Fatal(err)
	}
	if resp == nil || resp.State != message.ToolResultError || !strings.Contains(respText(t, resp), "does not support deletion") {
		t.Fatalf("unsupported backend: expected a clear error, got %+v", resp)
	}
}

func TestSearchMemoryExposesIDs(t *testing.T) {
	ctx := context.Background()
	s := &fakeMemoryStore{mems: map[string]Memory{"a": {ID: "a", Text: "alpha"}}}
	tl := newSearchMemoryTool(s, "u", "agent", false)
	resp, err := tl.Execute(ctx, map[string]any{"keywords": []any{"alpha"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(respText(t, resp), "(id: a)") {
		t.Fatalf("search output must expose the memory ID, got %q", respText(t, resp))
	}
}

func TestNewMemoryToolsIncludesDelete(t *testing.T) {
	tools := NewMemoryTools(&fakeMemoryStore{}, "u", "agent", false)
	names := make(map[string]bool)
	for _, tl := range tools {
		names[tl.Name()] = true
	}
	for _, want := range []string{"search_memory", "add_memory", "delete_memory", "edit_memory", "list_memory"} {
		if !names[want] {
			t.Fatalf("NewMemoryTools missing %q (got %v)", want, names)
		}
	}
}
