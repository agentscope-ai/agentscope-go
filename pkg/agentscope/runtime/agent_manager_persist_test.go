package runtime

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/model"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/storage"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/tool"
)

func mockResolver(m model.ChatModel) AgentResolver {
	return func(_ context.Context, _ *storage.AgentRecord) (model.ChatModel, []tool.Tool, error) {
		return m, nil, nil
	}
}

func TestPersistOnSpawnAndFinish(t *testing.T) {
	store := storage.NewInMemoryFullStorage()
	am := NewPersistentAgentManager(nil, nil, store, "u1")
	ma, err := am.Spawn(context.Background(), &amMockChatModel{}, &AgentConfig{Name: "persisted", ModelName: "mock"}, "task")
	if err != nil {
		t.Fatal(err)
	}
	rec, err := store.LoadAgent(context.Background(), "u1", ma.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Runtime == nil || rec.Runtime.Status != "done" || rec.Runtime.Task != "task" {
		t.Fatalf("record runtime = %+v", rec.Runtime)
	}
	if rec.Runtime.Output != "done" {
		t.Fatalf("output = %q, want done", rec.Runtime.Output)
	}
	if rec.ModelName != "mock" || rec.CreatedAt.IsZero() {
		t.Fatalf("record = %+v", rec)
	}
}

func TestRecoverTerminalAgent(t *testing.T) {
	store := storage.NewInMemoryFullStorage()
	src := NewPersistentAgentManager(nil, nil, store, "u1")
	ma, err := src.Spawn(context.Background(), &amMockChatModel{}, &AgentConfig{Name: "term"}, "task")
	if err != nil {
		t.Fatal(err)
	}

	// A fresh manager over the same store recovers the finished agent.
	dst := NewPersistentAgentManager(nil, nil, store, "u1")
	recovered, err := dst.Recover(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(recovered) != 1 || recovered[0].ID != ma.ID {
		t.Fatalf("recovered = %+v", recovered)
	}
	info := recovered[0].Info()
	if info.Status != AgentStatusDone || info.Result == nil || info.Result.Output != "done" {
		t.Fatalf("recovered info = %+v", info)
	}
	// Recovering again skips the already-tracked agent.
	again, err := dst.Recover(context.Background(), nil)
	if err != nil || len(again) != 0 {
		t.Fatalf("second recover = %d, %v; want 0", len(again), err)
	}
}

func TestRecoverRerunRunningBackground(t *testing.T) {
	store := storage.NewInMemoryFullStorage()
	rec := &storage.AgentRecord{
		ID: "r1", UserID: "u1", Name: "bg", SystemPrompt: "p", ModelName: "mock",
		Runtime: &storage.AgentRuntimeRecord{Task: "redo", Background: true, Status: "running", MaxIters: 5, TimeoutSeconds: 5},
	}
	if err := store.SaveAgent(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	am := NewPersistentAgentManager(nil, nil, store, "u1")
	recovered, err := am.Recover(context.Background(), mockResolver(&amMockChatModel{}))
	if err != nil {
		t.Fatal(err)
	}
	if len(recovered) != 1 || recovered[0].ID != "r1" {
		t.Fatalf("recovered = %+v", recovered)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := recovered[0].Wait(ctx); err != nil {
		t.Fatal(err)
	}
	if recovered[0].Info().Status != AgentStatusDone {
		t.Fatalf("status = %v, want done", recovered[0].Info().Status)
	}
	updated, _ := store.LoadAgent(context.Background(), "u1", "r1")
	if updated.Runtime.Status != "done" {
		t.Fatalf("persisted status = %q, want done", updated.Runtime.Status)
	}
}

func TestRecoverRunningWithoutResolver(t *testing.T) {
	store := storage.NewInMemoryFullStorage()
	rec := &storage.AgentRecord{
		ID: "r2", UserID: "u1", Name: "bg",
		Runtime: &storage.AgentRuntimeRecord{Task: "redo", Background: true, Status: "running"},
	}
	if err := store.SaveAgent(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	am := NewPersistentAgentManager(nil, nil, store, "u1")
	recovered, err := am.Recover(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(recovered) != 1 {
		t.Fatalf("recovered = %d, want 1", len(recovered))
	}
	info := recovered[0].Info()
	if info.Status != AgentStatusStopped || info.Err == nil {
		t.Fatalf("info = %+v, want stopped with error", info)
	}
}

func TestRecoverSkipsPlainConfig(t *testing.T) {
	store := storage.NewInMemoryFullStorage()
	if err := store.SaveAgent(context.Background(), &storage.AgentRecord{ID: "plain", UserID: "u1", Name: "cfg"}); err != nil {
		t.Fatal(err)
	}
	am := NewPersistentAgentManager(nil, nil, store, "u1")
	recovered, err := am.Recover(context.Background(), nil)
	if err != nil || len(recovered) != 0 {
		t.Fatalf("recovered = %d, %v; want 0 (plain config skipped)", len(recovered), err)
	}
}

func TestRecoverNoStore(t *testing.T) {
	am := NewAgentManager(nil, nil)
	if _, err := am.Recover(context.Background(), nil); err == nil {
		t.Fatal("expected error without store")
	}
}

func TestPersistFailureNonFatal(t *testing.T) {
	am := NewPersistentAgentManager(nil, nil, failingAgentStore{}, "u1")
	ma, err := am.Spawn(context.Background(), &amMockChatModel{}, &AgentConfig{Name: "x"}, "task")
	if err != nil {
		t.Fatal(err)
	}
	if ma.Info().Status != AgentStatusDone {
		t.Fatalf("status = %v, want done despite persist failure", ma.Info().Status)
	}
}

type failingAgentStore struct{}

func (failingAgentStore) SaveAgent(context.Context, *storage.AgentRecord) error {
	return errors.New("persist boom")
}
func (failingAgentStore) LoadAgent(context.Context, string, string) (*storage.AgentRecord, error) {
	return nil, errors.New("not found")
}
func (failingAgentStore) ListAgents(context.Context, string) ([]*storage.AgentRecord, error) {
	return nil, nil
}
func (failingAgentStore) DeleteAgent(context.Context, string, string) error { return nil }

func TestSessionEngineRecoverAgents(t *testing.T) {
	store := storage.NewInMemoryFullStorage()
	rec := &storage.AgentRecord{
		ID: "se1", UserID: "u1", Name: "bg", ModelName: "mock",
		Runtime: &storage.AgentRuntimeRecord{Task: "redo", Background: true, Status: "running", TimeoutSeconds: 5},
	}
	if err := store.SaveAgent(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	se := NewSessionEngineWithAgentPersistence(SessionEngineConfig{}, AgentPersistenceConfig{
		Store:    store,
		UserID:   "u1",
		Resolver: mockResolver(&amMockChatModel{}),
	})
	recovered, err := se.RecoverAgents(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(recovered) != 1 || recovered[0].ID != "se1" {
		t.Fatalf("recovered = %+v", recovered)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := recovered[0].Wait(ctx); err != nil {
		t.Fatal(err)
	}

	// Without an AgentStore, recovery errors.
	plain := NewSessionEngine(SessionEngineConfig{})
	if _, err := plain.RecoverAgents(context.Background()); err == nil {
		t.Fatal("expected error without AgentStore")
	}
}
