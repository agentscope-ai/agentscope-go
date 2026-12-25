package app

import (
	"context"
	"testing"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/storage"
)

type fakeScheduleStore struct {
	recs map[string]*storage.ScheduleRecord
}

func newFakeScheduleStore() *fakeScheduleStore {
	return &fakeScheduleStore{recs: make(map[string]*storage.ScheduleRecord)}
}

func (s *fakeScheduleStore) SaveSchedule(_ context.Context, r *storage.ScheduleRecord) error {
	cp := *r
	s.recs[r.ID] = &cp
	return nil
}

func (s *fakeScheduleStore) DeleteSchedule(_ context.Context, id string) error {
	delete(s.recs, id)
	return nil
}

func (s *fakeScheduleStore) ListAllSchedules(_ context.Context) ([]*storage.ScheduleRecord, error) {
	out := make([]*storage.ScheduleRecord, 0, len(s.recs))
	for _, r := range s.recs {
		cp := *r
		out = append(out, &cp)
	}
	return out, nil
}

func TestSchedulerPersistOnCreate(t *testing.T) {
	fs := &fakeScheduler{}
	m := NewSchedulerManager(fs, nil)
	store := newFakeScheduleStore()
	m.SetStore(store)
	rec, err := m.Create(context.Background(), CreateScheduleRequest{
		SessionID: "s1", CronExpr: "0 9 * * *", Input: "hi",
	})
	if err != nil {
		t.Fatal(err)
	}
	sr, ok := store.recs[rec.ID]
	if !ok {
		t.Fatalf("schedule not persisted: %+v", store.recs)
	}
	if sr.SessionID != "s1" || sr.CronExpr != "0 9 * * *" || sr.Input != "hi" || sr.Status != "active" {
		t.Fatalf("persisted record mismatch: %+v", sr)
	}
}

func TestSchedulerCancelDeletesPersisted(t *testing.T) {
	fs := &fakeScheduler{}
	m := NewSchedulerManager(fs, nil)
	store := newFakeScheduleStore()
	m.SetStore(store)
	rec, err := m.Create(context.Background(), CreateScheduleRequest{
		SessionID: "s1", CronExpr: "0 9 * * *", Input: "hi",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Cancel(context.Background(), rec.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.recs[rec.ID]; ok {
		t.Fatal("canceled schedule must be removed from the store")
	}
}

func TestSchedulerRestoreReArms(t *testing.T) {
	store := newFakeScheduleStore()
	store.recs["sched-1"] = &storage.ScheduleRecord{
		ID: "sched-1", SessionID: "s1", CronExpr: "0 9 * * *", Input: "hi", Status: "active",
	}
	store.recs["sched-2"] = &storage.ScheduleRecord{
		ID: "sched-2", SessionID: "s2", Input: "once", Status: "active", RunOnce: true,
	}
	store.recs["sched-done"] = &storage.ScheduleRecord{
		ID: "sched-done", SessionID: "s3", CronExpr: "0 9 * * *", Input: "x", Status: "completed",
	}
	fs := &fakeScheduler{}
	m := NewSchedulerManager(fs, nil)
	m.SetStore(store)
	n, err := m.Restore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("restored %d, want 2 (terminal schedule skipped)", n)
	}
	if _, ok := m.Get("sched-1"); !ok {
		t.Fatal("sched-1 not re-armed under its original ID")
	}
	if _, ok := m.Get("sched-2"); !ok {
		t.Fatal("sched-2 not re-armed")
	}
	if _, ok := m.Get("sched-done"); ok {
		t.Fatal("terminal schedule must not be re-armed")
	}
	if len(fs.tasks) != 2 {
		t.Fatalf("scheduler armed %d tasks, want 2", len(fs.tasks))
	}
}

func TestSchedulerRestoreNoStoreIsNoop(t *testing.T) {
	m := NewSchedulerManager(&fakeScheduler{}, nil)
	n, err := m.Restore(context.Background())
	if err != nil || n != 0 {
		t.Fatalf("Restore with no store = %d, %v; want 0, nil", n, err)
	}
}

func TestSchedulerRestoreRunOncePreserved(t *testing.T) {
	store := newFakeScheduleStore()
	store.recs["once-1"] = &storage.ScheduleRecord{
		ID: "once-1", SessionID: "s1", Input: "once", Status: "active", RunOnce: true,
	}
	m := NewSchedulerManager(&fakeScheduler{}, nil)
	m.SetStore(store)
	if _, err := m.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The re-armed schedule must still be recorded as run-once in the store.
	sr := store.recs["once-1"]
	if sr == nil || !sr.RunOnce {
		t.Fatalf("RunOnce not preserved through restore: %+v", sr)
	}
}
