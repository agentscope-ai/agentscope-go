package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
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

// Regression (PR #323 review): Restore skips paused schedules, so after a
// restart Cancel could not find the ID in memory and returned before
// deleting the stored row: DELETE answered 204 but the row survived. The
// delete must remove the row without re-arming anything.
func TestSchedulerCancelPausedAfterRestore(t *testing.T) {
	store := newFakeScheduleStore()
	first := NewSchedulerManager(&fakeScheduler{}, nil)
	first.SetStore(store)
	rec, err := first.Create(context.Background(), CreateScheduleRequest{
		SessionID: "s1", CronExpr: "0 9 * * *", Input: "hi",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := first.Update(rec.ID, func(r *ScheduleRecord) { r.Status = "paused" }); !ok {
		t.Fatal("pause reported not found")
	}

	fs := &fakeScheduler{}
	restored := NewSchedulerManager(fs, nil)
	restored.SetStore(store)
	n, err := restored.Restore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("restored %d, want 0 (a paused schedule stays paused)", n)
	}
	if _, ok := restored.Get(rec.ID); ok {
		t.Fatal("paused schedule must not be re-armed")
	}
	if err := restored.Cancel(context.Background(), rec.ID); err != nil {
		t.Fatalf("deleting a paused schedule must succeed, got %v", err)
	}
	if _, ok := store.recs[rec.ID]; ok {
		t.Fatal("the paused schedule's row must be deleted from the store")
	}
	if len(fs.tasks) != 0 {
		t.Fatalf("delete must not arm anything, armed %d tasks", len(fs.tasks))
	}
}

func TestSchedulerCancelUnknownIDIsNoop(t *testing.T) {
	store := newFakeScheduleStore()
	m := NewSchedulerManager(&fakeScheduler{}, nil)
	m.SetStore(store)
	if err := m.Cancel(context.Background(), "ghost"); err != nil {
		t.Fatalf("unknown id must stay an idempotent no-op, got %v", err)
	}
}

func TestSchedulerCancelAbsentDeleteErrorSurfaces(t *testing.T) {
	storeErr := errors.New("disk on fire")
	store := &failingDeleteStore{fakeScheduleStore: newFakeScheduleStore(), err: storeErr}
	m := NewSchedulerManager(&fakeScheduler{}, nil)
	m.SetStore(store)
	err := m.Cancel(context.Background(), "paused-elsewhere")
	var derr *ScheduleDeleteError
	if !errors.As(err, &derr) || derr.ID != "paused-elsewhere" {
		t.Fatalf("a failed durable delete must surface as *ScheduleDeleteError, got %v", err)
	}
	if !errors.Is(err, storeErr) {
		t.Fatalf("the store error must unwrap, got %v", err)
	}
}

func TestDeleteScheduleRoutePausedAfterRestore(t *testing.T) {
	store := newFakeScheduleStore()
	first := NewSchedulerManager(&fakeScheduler{}, nil)
	first.SetStore(store)
	rec, err := first.Create(context.Background(), CreateScheduleRequest{
		SessionID: "s1", CronExpr: "0 9 * * *", Input: "hi",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := first.Update(rec.ID, func(r *ScheduleRecord) { r.Status = "paused" }); !ok {
		t.Fatal("pause reported not found")
	}
	a := &App{schedulerMgr: NewSchedulerManager(&fakeScheduler{}, nil)}
	a.schedulerMgr.SetStore(store)
	if _, err := a.schedulerMgr.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("DELETE /api/schedule/{id}", a.handleDeleteSchedule)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/api/schedule/"+rec.ID, nil))
	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204 (%s)", w.Code, w.Body.String())
	}
	if _, ok := store.recs[rec.ID]; ok {
		t.Fatal("204 must mean the stored row is gone, not just the in-memory record")
	}
}

type cancelErrScheduler struct{ *fakeScheduler }

func (s *cancelErrScheduler) Cancel(context.Context, string) error {
	return errors.New("scheduler cancel boom")
}

// A scheduler.Cancel error is logged, not surfaced: the record is authoritative
// and the durable store delete still lands, so Cancel reports success.
func TestSchedulerCancelSchedulerErrorIsNotFatal(t *testing.T) {
	store := newFakeScheduleStore()
	fs := &cancelErrScheduler{fakeScheduler: &fakeScheduler{}}
	m := NewSchedulerManager(fs, nil)
	m.SetStore(store)
	rec, err := m.Create(context.Background(), CreateScheduleRequest{
		SessionID: "s1", CronExpr: "0 9 * * *", Input: "hi",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Cancel(context.Background(), rec.ID); err != nil {
		t.Fatalf("a scheduler cancel error is logged, not surfaced: %v", err)
	}
	if _, ok := store.recs[rec.ID]; ok {
		t.Fatal("the row must still be deleted when the scheduler cancel errors")
	}
	if got, ok := m.Get(rec.ID); !ok || got.Status != "canceled" {
		t.Fatalf("record must be canceled: %+v", got)
	}
}
