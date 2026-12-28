package memory

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// consolidateFakeStore is a deterministic MemoryStore with injectable
// failures and mutation tracking. Tests drive it sequentially.
type consolidateFakeStore struct {
	memories     []Memory
	listErr      error
	addErr       error
	deleteErr    error
	deleteErrIDs map[string]error
	addedTexts   []string
	deletedIDs   []string
	nextID       int
	deleteHook   func(id string)
}

func (s *consolidateFakeStore) Search(_ context.Context, _ string, _ string, _ *SearchOptions) ([]Memory, error) {
	return nil, nil
}

func (s *consolidateFakeStore) Add(_ context.Context, text string, userID string, agentID string) error {
	if s.addErr != nil {
		return s.addErr
	}
	s.nextID++
	s.memories = append(s.memories, Memory{
		ID: fmt.Sprintf("new_%d", s.nextID), Text: text, UserID: userID, AgentID: agentID, CreatedAt: time.Now(),
	})
	s.addedTexts = append(s.addedTexts, text)
	return nil
}

func (s *consolidateFakeStore) List(_ context.Context, userID string) ([]Memory, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	var out []Memory
	for _, mem := range s.memories {
		if mem.UserID == userID {
			out = append(out, mem)
		}
	}
	return out, nil
}

func (s *consolidateFakeStore) Delete(_ context.Context, id string) error {
	if s.deleteHook != nil {
		s.deleteHook(id)
	}
	if s.deleteErr != nil {
		return s.deleteErr
	}
	if err := s.deleteErrIDs[id]; err != nil {
		return err
	}
	for index, mem := range s.memories {
		if mem.ID == id {
			s.memories = append(s.memories[:index], s.memories[index+1:]...)
			s.deletedIDs = append(s.deletedIDs, id)
			return nil
		}
	}
	return fmt.Errorf("memory %q not found", id)
}

func (s *consolidateFakeStore) seed(id, text, agentID string, createdAt time.Time) {
	s.memories = append(s.memories, Memory{ID: id, Text: text, UserID: "u1", AgentID: agentID, CreatedAt: createdAt})
}

func joinSummarizer(_ context.Context, memories []Memory) (string, error) {
	return "consolidated: " + memories[0].Text, nil
}

func TestConsolidate_MergesDuplicates(t *testing.T) {
	store := &consolidateFakeStore{}
	now := time.Now()
	store.seed("m1", "User likes coffee", "a1", now)
	store.seed("m2", "user  likes\tcoffee", "a1", now)
	store.seed("m3", "prefers tea", "a1", now)

	var groupSizes []int
	report, err := Consolidate(context.Background(), store, "u1", ConsolidateOptions{
		Summarizer: func(ctx context.Context, memories []Memory) (string, error) {
			groupSizes = append(groupSizes, len(memories))
			return joinSummarizer(ctx, memories)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Examined != 3 || report.DuplicateGroups != 1 || report.Merged != 1 || report.Added != 1 || report.Deleted != 2 || report.Pruned != 0 {
		t.Fatalf("unexpected report: %+v", report)
	}
	if len(groupSizes) != 1 || groupSizes[0] != 2 {
		t.Fatalf("summarizer must receive the duplicate group, got sizes %v", groupSizes)
	}
	if len(store.memories) != 2 {
		t.Fatalf("expected merged + singleton, got %d memories", len(store.memories))
	}
	if len(store.addedTexts) != 1 || !strings.HasPrefix(store.addedTexts[0], "consolidated:") {
		t.Fatalf("unexpected added texts: %v", store.addedTexts)
	}
}

func TestConsolidate_GroupsDoNotSpanAgents(t *testing.T) {
	store := &consolidateFakeStore{}
	now := time.Now()
	store.seed("m1", "same text", "a1", now)
	store.seed("m2", "same text", "a2", now)

	report, err := Consolidate(context.Background(), store, "u1", ConsolidateOptions{Summarizer: joinSummarizer})
	if err != nil {
		t.Fatal(err)
	}
	if report.DuplicateGroups != 0 || report.Merged != 0 || len(store.memories) != 2 {
		t.Fatalf("cross-agent memories must not merge: %+v", report)
	}
}

func TestConsolidate_PrunesStale(t *testing.T) {
	store := &consolidateFakeStore{}
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	store.seed("old", "stale fact", "a1", now.Add(-48*time.Hour))
	store.seed("fresh", "fresh fact", "a1", now.Add(-1*time.Hour))
	store.seed("unknown", "undated fact", "a1", time.Time{})

	report, err := Consolidate(context.Background(), store, "u1", ConsolidateOptions{
		MaxAge: 24 * time.Hour,
		Now:    func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Pruned != 1 || report.Examined != 3 {
		t.Fatalf("unexpected report: %+v", report)
	}
	if len(store.memories) != 2 || len(store.deletedIDs) != 1 || store.deletedIDs[0] != "old" {
		t.Fatalf("only the stale memory must be deleted, got %v", store.deletedIDs)
	}
}

func TestConsolidate_PruneBeforeMerge(t *testing.T) {
	store := &consolidateFakeStore{}
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	store.seed("old1", "dup text", "a1", now.Add(-48*time.Hour))
	store.seed("old2", "dup text", "a1", now.Add(-48*time.Hour))
	store.seed("keep1", "dup text", "a1", now)
	store.seed("keep2", "dup text", "a1", now)

	report, err := Consolidate(context.Background(), store, "u1", ConsolidateOptions{
		Summarizer: joinSummarizer,
		MaxAge:     24 * time.Hour,
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Pruned != 2 || report.Merged != 1 || report.Deleted != 2 || report.Added != 1 {
		t.Fatalf("unexpected report: %+v", report)
	}
	if len(store.memories) != 1 {
		t.Fatalf("expected only the consolidated memory, got %d", len(store.memories))
	}
}

func TestConsolidate_DryRun(t *testing.T) {
	store := &consolidateFakeStore{}
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	store.seed("m1", "dup", "a1", now)
	store.seed("m2", "dup", "a1", now)
	store.seed("old", "stale", "a1", now.Add(-48*time.Hour))

	report, err := Consolidate(context.Background(), store, "u1", ConsolidateOptions{
		Summarizer: joinSummarizer,
		MaxAge:     24 * time.Hour,
		Now:        func() time.Time { return now },
		DryRun:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Pruned != 1 || report.Merged != 1 || report.Added != 1 || report.Deleted != 2 {
		t.Fatalf("dry run must project the work: %+v", report)
	}
	if len(store.memories) != 3 || len(store.addedTexts) != 0 || len(store.deletedIDs) != 0 {
		t.Fatal("dry run must not mutate the store")
	}
}

func TestConsolidate_NilSummarizerPruneOnly(t *testing.T) {
	store := &consolidateFakeStore{}
	now := time.Now()
	store.seed("m1", "dup", "a1", now)
	store.seed("m2", "dup", "a1", now)

	report, err := Consolidate(context.Background(), store, "u1", ConsolidateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if report.DuplicateGroups != 1 || report.Merged != 0 || len(store.memories) != 2 {
		t.Fatalf("nil summarizer must skip merging: %+v", report)
	}
}

func TestConsolidate_SummarizerErrorIsolated(t *testing.T) {
	store := &consolidateFakeStore{}
	now := time.Now()
	store.seed("bad1", "first group", "a1", now)
	store.seed("bad2", "first group", "a1", now)
	store.seed("good1", "second group", "a1", now)
	store.seed("good2", "second group", "a1", now)
	boom := errors.New("summarizer boom")

	report, err := Consolidate(context.Background(), store, "u1", ConsolidateOptions{
		Summarizer: func(_ context.Context, memories []Memory) (string, error) {
			if memories[0].Text == "first group" {
				return "", boom
			}
			return "merged second", nil
		},
	})
	if !errors.Is(err, boom) {
		t.Fatalf("summarizer error must surface, got %v", err)
	}
	if report.Merged != 1 || report.Added != 1 || report.Deleted != 2 {
		t.Fatalf("the healthy group must still merge: %+v", report)
	}
	remaining := 0
	for _, mem := range store.memories {
		if mem.Text == "first group" {
			remaining++
		}
	}
	if remaining != 2 {
		t.Fatalf("failed group must stay untouched, %d originals left", remaining)
	}
}

func TestConsolidate_EmptySummaryRejected(t *testing.T) {
	store := &consolidateFakeStore{}
	now := time.Now()
	store.seed("m1", "dup", "a1", now)
	store.seed("m2", "dup", "a1", now)

	report, err := Consolidate(context.Background(), store, "u1", ConsolidateOptions{
		Summarizer: func(_ context.Context, _ []Memory) (string, error) { return "   ", nil },
	})
	if err == nil {
		t.Fatal("empty summary must be reported as an error")
	}
	if report.Merged != 0 || len(store.memories) != 2 {
		t.Fatalf("empty summary must leave the group untouched: %+v", report)
	}
}

func TestConsolidate_AddErrorKeepsOriginals(t *testing.T) {
	store := &consolidateFakeStore{addErr: errors.New("add down")}
	now := time.Now()
	store.seed("m1", "dup", "a1", now)
	store.seed("m2", "dup", "a1", now)

	report, err := Consolidate(context.Background(), store, "u1", ConsolidateOptions{Summarizer: joinSummarizer})
	if err == nil || !strings.Contains(err.Error(), "add down") {
		t.Fatalf("add failure must surface, got %v", err)
	}
	if report.Merged != 0 || report.Added != 0 || report.Deleted != 0 || len(store.memories) != 2 {
		t.Fatalf("add failure must not delete originals: %+v", report)
	}
}

func TestConsolidate_PartialDeleteFailure(t *testing.T) {
	store := &consolidateFakeStore{deleteErrIDs: map[string]error{"m2": errors.New("delete down")}}
	now := time.Now()
	store.seed("m1", "dup", "a1", now)
	store.seed("m2", "dup", "a1", now)

	report, err := Consolidate(context.Background(), store, "u1", ConsolidateOptions{Summarizer: joinSummarizer})
	if err == nil || !strings.Contains(err.Error(), "delete down") {
		t.Fatalf("delete failure must surface, got %v", err)
	}
	// Add-then-delete: the summary exists even though one original survived.
	if report.Merged != 1 || report.Added != 1 || report.Deleted != 1 {
		t.Fatalf("unexpected partial report: %+v", report)
	}
	if len(store.memories) != 2 {
		t.Fatalf("expected summary + surviving original, got %d", len(store.memories))
	}
}

func TestConsolidate_PruneErrorKeepsMemory(t *testing.T) {
	store := &consolidateFakeStore{deleteErr: errors.New("delete down")}
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	store.seed("old", "stale", "a1", now.Add(-48*time.Hour))

	report, err := Consolidate(context.Background(), store, "u1", ConsolidateOptions{
		MaxAge: 24 * time.Hour,
		Now:    func() time.Time { return now },
	})
	if err == nil || !strings.Contains(err.Error(), "delete down") {
		t.Fatalf("prune failure must surface, got %v", err)
	}
	if report.Pruned != 0 || len(store.memories) != 1 {
		t.Fatalf("failed prune must keep the memory: %+v", report)
	}
}

func TestConsolidate_Bounds(t *testing.T) {
	cases := []struct {
		name         string
		opts         ConsolidateOptions
		wantExamined int
		wantGroups   int
		wantMerged   int
	}{
		{"memory cap", ConsolidateOptions{Summarizer: joinSummarizer, MaxMemories: 2}, 2, 1, 1},
		{"group cap", ConsolidateOptions{Summarizer: joinSummarizer, MaxGroups: 1}, 6, 3, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &consolidateFakeStore{}
			now := time.Now()
			for group := 0; group < 3; group++ {
				text := fmt.Sprintf("group %d text", group)
				store.seed(fmt.Sprintf("g%d_1", group), text, "a1", now)
				store.seed(fmt.Sprintf("g%d_2", group), text, "a1", now)
			}
			report, err := Consolidate(context.Background(), store, "u1", tc.opts)
			if err != nil {
				t.Fatal(err)
			}
			if report.Examined != tc.wantExamined || report.DuplicateGroups != tc.wantGroups || report.Merged != tc.wantMerged {
				t.Fatalf("unexpected report: %+v", report)
			}
		})
	}
}

func TestConsolidate_AgentScope(t *testing.T) {
	store := &consolidateFakeStore{}
	now := time.Now()
	store.seed("a1_1", "dup", "a1", now)
	store.seed("a1_2", "dup", "a1", now)
	store.seed("a2_1", "dup", "a2", now)
	store.seed("a2_2", "dup", "a2", now)

	report, err := Consolidate(context.Background(), store, "u1", ConsolidateOptions{Summarizer: joinSummarizer, AgentID: "a2"})
	if err != nil {
		t.Fatal(err)
	}
	if report.Examined != 2 || report.Merged != 1 {
		t.Fatalf("agent scope must restrict the pass: %+v", report)
	}
	if len(store.deletedIDs) != 2 || store.deletedIDs[0] != "a2_1" || store.deletedIDs[1] != "a2_2" {
		t.Fatalf("only a2 originals may be deleted, got %v", store.deletedIDs)
	}
}

func TestConsolidate_ListError(t *testing.T) {
	boom := errors.New("list down")
	store := &consolidateFakeStore{listErr: boom}
	if _, err := Consolidate(context.Background(), store, "u1", ConsolidateOptions{}); !errors.Is(err, boom) {
		t.Fatalf("list error must propagate, got %v", err)
	}

	unsupported := &consolidateFakeStore{listErr: fmt.Errorf("fake: %w", ErrStoreUnsupported)}
	if _, err := Consolidate(context.Background(), unsupported, "u1", ConsolidateOptions{}); !errors.Is(err, ErrStoreUnsupported) {
		t.Fatalf("ErrStoreUnsupported must stay distinguishable, got %v", err)
	}
}

func TestConsolidate_Validation(t *testing.T) {
	cases := []struct {
		name   string
		store  MemoryStore
		userID string
	}{
		{"nil store", nil, "u1"},
		{"empty user", &consolidateFakeStore{}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Consolidate(context.Background(), tc.store, tc.userID, ConsolidateOptions{}); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestConsolidate_CanceledContext(t *testing.T) {
	store := &consolidateFakeStore{}
	store.seed("m1", "dup", "a1", time.Now())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Consolidate(ctx, store, "u1", ConsolidateOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx must abort, got %v", err)
	}
}

func TestConsolidate_InMemoryStoreIntegration(t *testing.T) {
	store := NewInMemoryStore()
	ctx := context.Background()
	for _, text := range []string{"likes coffee", "LIKES  COFFEE", "prefers tea"} {
		if err := store.Add(ctx, text, "u1", "a1"); err != nil {
			t.Fatal(err)
		}
	}
	report, err := Consolidate(ctx, store, "u1", ConsolidateOptions{Summarizer: joinSummarizer})
	if err != nil {
		t.Fatal(err)
	}
	if report.Merged != 1 || report.Deleted != 2 {
		t.Fatalf("unexpected report: %+v", report)
	}
	list, err := store.List(ctx, "u1")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("expected 2 memories after consolidation, got %d", len(list))
	}
}

func TestLongTermMemoryMiddleware_Consolidate(t *testing.T) {
	store := NewInMemoryStore()
	ctx := context.Background()
	_ = store.Add(ctx, "dup fact", "u1", "a1")
	_ = store.Add(ctx, "dup fact", "u1", "a1")

	mw, err := New(&Config{UserID: "u1", Store: store})
	if err != nil {
		t.Fatal(err)
	}
	report, err := mw.Consolidate(ctx, ConsolidateOptions{Summarizer: joinSummarizer})
	if err != nil {
		t.Fatal(err)
	}
	if report.Merged != 1 || report.Deleted != 2 {
		t.Fatalf("middleware delegate must consolidate its own store: %+v", report)
	}
}

func TestConsolidate_CanceledMidRun(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name       string
		opts       ConsolidateOptions
		seed       func(*consolidateFakeStore)
		wantPruned int
		wantAdded  int
	}{
		{
			name: "canceled during prune",
			opts: ConsolidateOptions{MaxAge: 24 * time.Hour, Now: func() time.Time { return now }},
			seed: func(store *consolidateFakeStore) {
				store.seed("old1", "stale one", "a1", now.Add(-48*time.Hour))
				store.seed("old2", "stale two", "a1", now.Add(-48*time.Hour))
			},
			wantPruned: 1,
		},
		{
			name: "canceled during merge deletes",
			opts: ConsolidateOptions{Summarizer: joinSummarizer},
			seed: func(store *consolidateFakeStore) {
				store.seed("d1", "dup", "a1", now)
				store.seed("d2", "dup", "a1", now)
				store.seed("d3", "dup", "a1", now)
			},
			wantAdded: 1,
		},
		{
			name: "canceled inside summarizer",
			opts: ConsolidateOptions{},
			seed: func(store *consolidateFakeStore) {
				store.seed("d1", "dup", "a1", now)
				store.seed("d2", "dup", "a1", now)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &consolidateFakeStore{}
			tc.seed(store)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			store.deleteHook = func(string) { cancel() }
			opts := tc.opts
			if tc.name == "canceled inside summarizer" {
				opts.Summarizer = func(context.Context, []Memory) (string, error) {
					cancel()
					return "merged", nil
				}
			}
			report, err := Consolidate(ctx, store, "u1", opts)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("mid-run cancellation must surface, got %v", err)
			}
			if report.Pruned != tc.wantPruned || report.Added != tc.wantAdded {
				t.Fatalf("unexpected partial report: %+v", report)
			}
		})
	}
}
