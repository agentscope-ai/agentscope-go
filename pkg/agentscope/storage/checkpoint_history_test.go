package storage

import (
	"context"
	"sync"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/agent"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

func newHistoryStore(t *testing.T, limit int) *InMemoryCheckpointHistoryStorage {
	t.Helper()
	s, err := NewInMemoryCheckpointHistoryStorage(limit)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestCheckpointHistoryAtomicClaimsAndLifetime(t *testing.T) {
	ctx := context.Background()
	h := newHistoryStore(t, 1)
	src := &agent.AgentState{SessionID: "src"}
	data := agent.CheckpointConversation{Format: 1, SourceSchema: 1}
	generation, err := h.SaveHistoryCheckpoint(ctx, "src", 0, src, &data)
	if err != nil {
		t.Fatal(err)
	}
	revs, _ := h.ListCheckpointRevisions(ctx, "src")
	_, lifetime, err := h.ReadCheckpointRevision(ctx, "src", revs[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.SaveHistoryCheckpoint(ctx, "src", generation, src, &data); err != nil {
		t.Fatal(err)
	}
	if _, err := h.SaveHistoryCheckpoint(ctx, "src", generation, &agent.AgentState{SessionID: "src", Summary: "stale"}, &data); err == nil {
		t.Fatal("stale write replaced latest")
	}
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for range 2 {
		wg.Go(func() {
			results <- h.CreateCheckpointFork(ctx, "src", lifetime, &agent.AgentState{SessionID: "one-fork"})
		})
	}
	wg.Wait()
	close(results)
	passes := 0
	for err := range results {
		if err == nil {
			passes++
		}
	}
	if passes != 1 {
		t.Fatalf("atomic fork after prune successes = %d, want 1", passes)
	}
	if err := h.DeleteSession(ctx, "src"); err != nil {
		t.Fatal(err)
	}
	if err := h.SaveState(ctx, "src", src); err != nil {
		t.Fatal(err)
	}
	if err := h.CreateCheckpointFork(ctx, "src", lifetime, &agent.AgentState{SessionID: "stale-fork"}); err == nil {
		t.Fatal("deleted source lifetime was accepted after recreation")
	}
}

func TestCheckpointHistoryStorageOwnsStateAndRejectsCanceledWrites(t *testing.T) {
	ctx := context.Background()
	if _, err := NewInMemoryCheckpointHistoryStorage(0); err == nil {
		t.Fatal("zero limit accepted")
	}
	h := newHistoryStore(t, 2)
	if _, err := h.LoadState(ctx, "missing"); err == nil {
		t.Fatal("unknown latest returned")
	}
	if _, err := h.ListCheckpointRevisions(ctx, "missing"); err == nil {
		t.Fatal("unknown history returned")
	}
	if err := h.DeleteSession(ctx, "missing"); err == nil {
		t.Fatal("unknown delete succeeded")
	}
	r := agent.CheckpointConversation{Format: 1, Messages: []agent.CheckpointTranscriptMessage{{Role: message.RoleUser, Text: "before"}}}
	if gen, err := h.CheckpointGeneration(ctx, "src"); err != nil || gen != 0 {
		t.Fatalf("absent generation: %d, %v", gen, err)
	}
	state := &agent.AgentState{SessionID: "src", Summary: "saved summary"}
	gen, err := h.SaveHistoryCheckpoint(ctx, "src", 0, state, &r)
	if err != nil || gen == 0 {
		t.Fatalf("save checkpoint: %d, %v", gen, err)
	}
	r.Messages[0].Text, state.Summary = "modified", "modified"
	revs, err := h.ListCheckpointRevisions(ctx, "src")
	if err != nil || len(revs) != 1 {
		t.Fatalf("list revisions: %v, %v", revs, err)
	}
	copy, _, err := h.ReadCheckpointRevision(ctx, "src", revs[0])
	if err != nil || copy.Messages[0].Text != "before" {
		t.Fatalf("stored revision unexpectedly changed: %+v, %v", copy, err)
	}
	copy.Messages[0].Text = "after read"
	again, _, err := h.ReadCheckpointRevision(ctx, "src", revs[0])
	if err != nil || again.Messages[0].Text != "before" {
		t.Fatal("returned revision aliases storage")
	}
	latest, err := h.LoadState(ctx, "src")
	if err != nil || latest.Summary != "saved summary" {
		t.Fatalf("latest state aliases caller memory: %v, %v", latest, err)
	}
	sessions, err := h.ListSessions(ctx)
	if err != nil || len(sessions) != 1 || sessions[0].SessionID != "src" {
		t.Fatalf("session list polluted: %+v, %v", sessions, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := h.SaveHistoryCheckpoint(canceled, "src", gen, state, &r); err == nil {
		t.Fatal("canceled write succeeded")
	}
	if _, err := h.LoadState(canceled, "src"); err == nil {
		t.Fatal("canceled read succeeded")
	}
	if _, err := h.ListSessions(canceled); err == nil {
		t.Fatal("canceled session list succeeded")
	}
	if _, err := h.ListCheckpointRevisions(canceled, "src"); err == nil {
		t.Fatal("canceled revision list succeeded")
	}
	if _, _, err := h.ReadCheckpointRevision(canceled, "src", revs[0]); err == nil {
		t.Fatal("canceled revision read succeeded")
	}
	if err := h.DeleteSession(canceled, "src"); err == nil {
		t.Fatal("canceled delete succeeded")
	}
	if err := h.SaveState(ctx, "", state); err == nil {
		t.Fatal("empty session was written")
	}
	if err := h.CreateCheckpointFork(ctx, "src", gen, nil); err == nil {
		t.Fatal("nil fork destination was written")
	}
}

func TestCheckpointHistoryCannotOverwriteInterveningOrdinarySave(t *testing.T) {
	ctx := context.Background()
	h := newHistoryStore(t, 3)
	if err := h.SaveState(ctx, "src", &agent.AgentState{Summary: "before"}); err != nil {
		t.Fatal(err)
	}
	expected, err := h.CheckpointGeneration(ctx, "src")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.SaveState(ctx, "src", &agent.AgentState{Summary: "new ordinary save"}); err != nil {
		t.Fatal(err)
	}
	snapshot := agent.CheckpointConversation{Format: 1, SourceSchema: 1, Summary: "stale"}
	if _, err := h.SaveHistoryCheckpoint(ctx, "src", expected, &agent.AgentState{Summary: "stale"}, &snapshot); err == nil {
		t.Fatal("stale completed reply replaced newer ordinary latest")
	}
	latest, err := h.LoadState(ctx, "src")
	if err != nil || latest.Summary != "new ordinary save" {
		t.Fatalf("authoritative state changed: %+v, %v", latest, err)
	}
	if revs, err := h.ListCheckpointRevisions(ctx, "src"); err != nil || len(revs) != 0 {
		t.Fatalf("stale save appended history: %+v, %v", revs, err)
	}
}
