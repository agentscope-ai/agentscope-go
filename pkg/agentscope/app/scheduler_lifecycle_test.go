package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/schedule"
	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/storage"
)

// failRearmScheduler accepts the first Schedule and fails every re-arm.
type failRearmScheduler struct {
	*fakeScheduler
	rearmErr error
}

func (s *failRearmScheduler) Schedule(ctx context.Context, task *schedule.Task, fn schedule.TaskFunc) (string, error) {
	if len(s.fakeScheduler.tasks) > 0 {
		return "", s.rearmErr
	}
	return s.fakeScheduler.Schedule(ctx, task, fn)
}

// gatedCreateScheduler parks the first Schedule call until released, so a
// Cancel can land after the record is published but before Create persists.
type gatedCreateScheduler struct {
	*fakeScheduler
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *gatedCreateScheduler) Schedule(ctx context.Context, task *schedule.Task, fn schedule.TaskFunc) (string, error) {
	s.once.Do(func() {
		s.entered <- struct{}{}
		<-s.release
	})
	return s.fakeScheduler.Schedule(ctx, task, fn)
}

// failingDeleteStore simulates a store whose delete fails durably.
type failingDeleteStore struct {
	*fakeScheduleStore
	err error
}

func (s *failingDeleteStore) DeleteSchedule(context.Context, string) error { return s.err }

// Regression: a RunOnce schedule reached "completed" in memory but stayed
// "active" in the store, so a fresh manager re-executed it after a restart.
func TestSchedulerRunOnceFirePersistsCompletion(t *testing.T) {
	fs := &fakeScheduler{}
	manager := NewSchedulerManager(fs, nil)
	log := &chatCallLog{}
	manager.setChatFn(log.fn)
	store := newFakeScheduleStore()
	manager.SetStore(store)
	rec, err := manager.Create(context.Background(), CreateScheduleRequest{
		SessionID: "s1", CronExpr: "* * * * *", Input: "hi", RunOnce: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := fs.fns[0](context.Background(), fs.tasks[0]); err != nil {
		t.Fatal(err)
	}
	sr := store.recs[rec.ID]
	if sr == nil || sr.Status != "completed" || sr.LastFireAt.IsZero() {
		t.Fatalf("completion must be persisted with the fire time, got %+v", sr)
	}

	fs2 := &fakeScheduler{}
	manager2 := NewSchedulerManager(fs2, nil)
	log2 := &chatCallLog{}
	manager2.setChatFn(log2.fn)
	manager2.SetStore(store)
	count, err := manager2.Restore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if count != 0 || len(fs2.tasks) != 0 || log2.count() != 0 {
		t.Fatalf("a completed one-shot must not re-run after restart: restored=%d tasks=%d chats=%d", count, len(fs2.tasks), log2.count())
	}
}

func TestSchedulerNoCronFirePersistsCompletion(t *testing.T) {
	fs := &fakeScheduler{}
	manager := NewSchedulerManager(fs, nil)
	manager.setChatFn((&chatCallLog{}).fn)
	store := newFakeScheduleStore()
	manager.SetStore(store)
	rec, err := manager.Create(context.Background(), CreateScheduleRequest{
		SessionID: "s1", Input: "once",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := fs.fns[0](context.Background(), fs.tasks[0]); err != nil {
		t.Fatal(err)
	}
	if sr := store.recs[rec.ID]; sr == nil || sr.Status != "completed" {
		t.Fatalf("a fired no-cron schedule must persist completed, got %+v", sr)
	}
	fs2 := &fakeScheduler{}
	manager2 := NewSchedulerManager(fs2, nil)
	manager2.SetStore(store)
	count, err := manager2.Restore(context.Background())
	if err != nil || count != 0 || len(fs2.tasks) != 0 {
		t.Fatalf("completed no-cron schedule re-armed: count=%d tasks=%d err=%v", count, len(fs2.tasks), err)
	}
}

// Regression: pausing via Update changed only memory; the store kept an
// "active" row that Restore re-armed after a restart.
func TestSchedulerPausePersistsAndRestoreSkips(t *testing.T) {
	fs := &fakeScheduler{}
	manager := NewSchedulerManager(fs, nil)
	manager.setChatFn((&chatCallLog{}).fn)
	store := newFakeScheduleStore()
	manager.SetStore(store)
	rec, err := manager.Create(context.Background(), CreateScheduleRequest{
		SessionID: "s1", CronExpr: "0 9 * * *", Input: "hi",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := manager.Update(rec.ID, func(r *ScheduleRecord) { r.Status = "paused" }); !ok {
		t.Fatal("pause reported not found")
	}
	if sr := store.recs[rec.ID]; sr == nil || sr.Status != "paused" {
		t.Fatalf("the pause must reach the store, got %+v", sr)
	}
	// An input-only patch must persist too.
	if _, ok := manager.Update(rec.ID, func(r *ScheduleRecord) { r.Input = "patched" }); !ok {
		t.Fatal("input patch reported not found")
	}
	if sr := store.recs[rec.ID]; sr == nil || sr.Input != "patched" || sr.Status != "paused" {
		t.Fatalf("accepted updates must persist, got %+v", sr)
	}
	fs2 := &fakeScheduler{}
	manager2 := NewSchedulerManager(fs2, nil)
	manager2.SetStore(store)
	count, err := manager2.Restore(context.Background())
	if err != nil || count != 0 || len(fs2.tasks) != 0 {
		t.Fatalf("a paused schedule must not re-arm: count=%d tasks=%d err=%v", count, len(fs2.tasks), err)
	}
}

func TestSchedulerFailedRearmPersistsFailed(t *testing.T) {
	rearmErr := errors.New("scheduler unavailable")
	fs := &failRearmScheduler{fakeScheduler: &fakeScheduler{}, rearmErr: rearmErr}
	manager := NewSchedulerManager(fs, nil)
	manager.setChatFn((&chatCallLog{}).fn)
	store := newFakeScheduleStore()
	manager.SetStore(store)
	rec, err := manager.Create(context.Background(), CreateScheduleRequest{
		SessionID: "s1", CronExpr: "* * * * *", Input: "hi",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := fs.fns[0](context.Background(), fs.tasks[0]); !errors.Is(err, rearmErr) {
		t.Fatalf("fire must surface the re-arm error, got %v", err)
	}
	if sr := store.recs[rec.ID]; sr == nil || sr.Status != "failed" {
		t.Fatalf("a failed re-arm must persist failed, got %+v", sr)
	}
	fs2 := &fakeScheduler{}
	manager2 := NewSchedulerManager(fs2, nil)
	manager2.SetStore(store)
	count, err := manager2.Restore(context.Background())
	if err != nil || count != 0 {
		t.Fatalf("a failed schedule must not re-arm: count=%d err=%v", count, err)
	}
}

// Regression: Restore re-saved records without the original UserID, so
// owner-scoped ListSchedules went from 1 row to 0 after a restart.
func TestSchedulerRestorePreservesUserID(t *testing.T) {
	store := storage.NewInMemoryFullStorage()
	ctx := context.Background()
	if err := store.SaveSchedule(ctx, &storage.ScheduleRecord{
		ID: "own-1", UserID: "u1", SessionID: "s1", CronExpr: "0 9 * * *",
		Input: "hi", Status: "active", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	fs := &fakeScheduler{}
	manager := NewSchedulerManager(fs, nil)
	manager.setChatFn((&chatCallLog{}).fn)
	manager.SetStore(store)
	count, err := manager.Restore(ctx)
	if err != nil || count != 1 {
		t.Fatalf("restore = %d, %v; want 1, nil", count, err)
	}
	rec, ok := manager.Get("own-1")
	if !ok || rec.UserID != "u1" {
		t.Fatalf("restored record lost its owner: %+v", rec)
	}
	list, err := store.ListSchedules(ctx, "u1")
	if err != nil || len(list) != 1 {
		t.Fatalf("owner-scoped list after restore = %d, %v; want 1", len(list), err)
	}
	// A fire re-persists the record; ownership must survive that write too.
	if err := fs.fns[0](ctx, fs.tasks[0]); err != nil {
		t.Fatal(err)
	}
	list, err = store.ListSchedules(ctx, "u1")
	if err != nil || len(list) != 1 {
		t.Fatalf("owner-scoped list after fire = %d, %v; want 1", len(list), err)
	}
}

func TestSchedulerCreatePersistsUserID(t *testing.T) {
	store := storage.NewInMemoryFullStorage()
	ctx := context.Background()
	manager := NewSchedulerManager(&fakeScheduler{}, nil)
	manager.SetStore(store)
	rec, err := manager.Create(ctx, CreateScheduleRequest{
		SessionID: "s1", CronExpr: "0 9 * * *", Input: "hi", UserID: "u2",
	})
	if err != nil {
		t.Fatal(err)
	}
	if rec.UserID != "u2" {
		t.Fatalf("record UserID = %q, want u2", rec.UserID)
	}
	list, err := store.ListSchedules(ctx, "u2")
	if err != nil || len(list) != 1 || list[0].ID != rec.ID {
		t.Fatalf("created schedule must be owner-scoped, got %d rows (%v)", len(list), err)
	}
}

func TestSchedulerRetireMissedPreservesUserID(t *testing.T) {
	store := newFakeScheduleStore()
	store.recs["own-missed"] = &storage.ScheduleRecord{
		ID: "own-missed", UserID: "u1", SessionID: "s1", Input: "hi",
		Status: "active", RunOnce: true, CreatedAt: time.Now().Add(-time.Hour),
	}
	manager := NewSchedulerManager(&fakeScheduler{}, nil)
	manager.SetStore(store)
	if _, err := manager.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	sr := store.recs["own-missed"]
	if sr == nil || sr.Status != "completed" || sr.UserID != "u1" {
		t.Fatalf("retirement must keep the owner, got %+v", sr)
	}
}

// Regression: Create's save and Cancel's delete must serialize under the entry
// lock. Here the save wins the lock first (gated mid-save); Cancel must wait
// and still remove the row afterwards.
func TestSchedulerCancelDuringCreateSaveNoResurrect(t *testing.T) {
	fs := &fakeScheduler{}
	manager := NewSchedulerManager(fs, nil)
	manager.setChatFn((&chatCallLog{}).fn)
	store := &gatedScheduleStore{
		fakeScheduleStore: newFakeScheduleStore(),
		entered:           make(chan struct{}, 1),
		release:           make(chan struct{}),
	}
	manager.SetStore(store)
	store.arm()

	createDone := make(chan error, 1)
	go func() {
		_, err := manager.create(context.Background(), CreateScheduleRequest{
			SessionID: "s1", CronExpr: "* * * * *", Input: "hi",
		}, "sched-gated", time.Now(), time.Time{}, false)
		createDone <- err
	}()
	select {
	case <-store.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("create never reached the persist")
	}
	cancelDone := make(chan error, 1)
	go func() { cancelDone <- manager.Cancel(context.Background(), "sched-gated") }()
	time.Sleep(100 * time.Millisecond)
	close(store.release)

	if err := <-createDone; err != nil {
		t.Fatal(err)
	}
	if err := <-cancelDone; err != nil {
		t.Fatal(err)
	}
	if _, ok := store.recs["sched-gated"]; ok {
		t.Fatal("Cancel must remove a row saved just before it")
	}
	if got, ok := manager.Get("sched-gated"); !ok || got.Status != "canceled" {
		t.Fatalf("record must be canceled: %+v", got)
	}
}

// The other interleaving: Cancel lands while Create is still inside Schedule,
// before any save. The late save must be skipped, not resurrect the schedule.
func TestSchedulerCancelBeforeCreateSaveSkipsPersist(t *testing.T) {
	fs := &gatedCreateScheduler{
		fakeScheduler: &fakeScheduler{},
		entered:       make(chan struct{}, 1),
		release:       make(chan struct{}),
	}
	manager := NewSchedulerManager(fs, nil)
	log := &chatCallLog{}
	manager.setChatFn(log.fn)
	store := newFakeScheduleStore()
	manager.SetStore(store)

	createDone := make(chan error, 1)
	go func() {
		_, err := manager.create(context.Background(), CreateScheduleRequest{
			SessionID: "s1", CronExpr: "* * * * *", Input: "hi",
		}, "sched-early", time.Now(), time.Time{}, false)
		createDone <- err
	}()
	select {
	case <-fs.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("create never reached Schedule")
	}
	if err := manager.Cancel(context.Background(), "sched-early"); err != nil {
		t.Fatal(err)
	}
	close(fs.release)
	if err := <-createDone; err != nil {
		t.Fatal(err)
	}
	if _, ok := store.recs["sched-early"]; ok {
		t.Fatal("a save after Cancel must be skipped, not resurrect the schedule")
	}
	if got, ok := manager.Get("sched-early"); !ok || got.Status != "canceled" {
		t.Fatalf("record must be canceled: %+v", got)
	}
	// Even if the armed task fires later, the canceled flag must stop the run.
	if err := fs.fns[0](context.Background(), fs.tasks[0]); err != nil {
		t.Fatal(err)
	}
	if log.count() != 0 {
		t.Fatal("a canceled schedule must not run chat")
	}
	if _, ok := store.recs["sched-early"]; ok {
		t.Fatal("a post-cancel fire must not re-save the record")
	}
}

// Regression: a failed store delete was logged and swallowed, so Cancel
// returned nil (HTTP 204) while an active row survived for Restore to re-arm.
func TestSchedulerCancelDeleteErrorSurfaces(t *testing.T) {
	storeErr := errors.New("disk on fire")
	store := &failingDeleteStore{fakeScheduleStore: newFakeScheduleStore(), err: storeErr}
	manager := NewSchedulerManager(&fakeScheduler{}, nil)
	manager.SetStore(store)
	rec, err := manager.Create(context.Background(), CreateScheduleRequest{
		SessionID: "s1", CronExpr: "0 9 * * *", Input: "hi",
	})
	if err != nil {
		t.Fatal(err)
	}
	err = manager.Cancel(context.Background(), rec.ID)
	if err == nil {
		t.Fatal("a failed durable delete must not report success")
	}
	var derr *ScheduleDeleteError
	if !errors.As(err, &derr) || derr.ID != rec.ID {
		t.Fatalf("error must be a *ScheduleDeleteError for the schedule, got %v", err)
	}
	if !errors.Is(err, storeErr) {
		t.Fatalf("the store error must unwrap, got %v", err)
	}
	if got, ok := manager.Get(rec.ID); !ok || got.Status != "canceled" {
		t.Fatalf("the in-memory chain must still be torn down: %+v", got)
	}
	if _, ok := store.recs[rec.ID]; !ok {
		t.Fatal("fixture: the row should still be present after a failed delete")
	}
}

func TestDeleteScheduleRouteDurableFailure(t *testing.T) {
	storeErr := errors.New("disk on fire")
	store := &failingDeleteStore{fakeScheduleStore: newFakeScheduleStore(), err: storeErr}
	app := &App{schedulerMgr: NewSchedulerManager(&fakeScheduler{}, nil)}
	app.schedulerMgr.SetStore(store)
	rec, err := app.schedulerMgr.Create(context.Background(), CreateScheduleRequest{
		SessionID: "s1", CronExpr: "0 9 * * *", Input: "hi",
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("DELETE /api/schedule/{id}", app.handleDeleteSchedule)

	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/api/schedule/"+rec.ID, nil))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("a non-durable cancellation must not answer 204, got %d (%s)", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "persisted") {
		t.Fatalf("the 500 body must explain the durability failure, got %q", w.Body.String())
	}

	// An unknown id cannot be confirmed deleted while the store is failing:
	// it may be a persisted row Restore never loaded (e.g. paused), so the
	// delete must report the durability failure, not a silent 204.
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/api/schedule/unknown", nil))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("unknown id with a failing store: status = %d, want 500", w.Code)
	}
}

func TestDeleteScheduleRouteSuccess(t *testing.T) {
	store := newFakeScheduleStore()
	app := &App{schedulerMgr: NewSchedulerManager(&fakeScheduler{}, nil)}
	app.schedulerMgr.SetStore(store)
	rec, err := app.schedulerMgr.Create(context.Background(), CreateScheduleRequest{
		SessionID: "s1", CronExpr: "0 9 * * *", Input: "hi",
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("DELETE /api/schedule/{id}", app.handleDeleteSchedule)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/api/schedule/"+rec.ID, nil))
	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204 (%s)", w.Code, w.Body.String())
	}
	if _, ok := store.recs[rec.ID]; ok {
		t.Fatal("a successful delete must remove the row")
	}

	// Unknown ids keep the idempotent 204 when the store confirms the no-op.
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/api/schedule/unknown", nil))
	if w.Code != http.StatusNoContent {
		t.Fatalf("unknown id: status = %d, want 204", w.Code)
	}
}

func TestPatchScheduleRoutePersistsPauseToStore(t *testing.T) {
	store := newFakeScheduleStore()
	app := &App{schedulerMgr: NewSchedulerManager(&fakeScheduler{}, nil)}
	app.schedulerMgr.SetStore(store)
	rec, err := app.schedulerMgr.Create(context.Background(), CreateScheduleRequest{
		SessionID: "s1", CronExpr: "0 9 * * *", Input: "hi",
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("PATCH /api/schedule/{id}", app.handleUpdateSchedule)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodPatch, "/api/schedule/"+rec.ID, strings.NewReader(`{"status":"paused"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	if sr := store.recs[rec.ID]; sr == nil || sr.Status != "paused" {
		t.Fatalf("the PATCH must reach the store, got %+v", sr)
	}
	manager2 := NewSchedulerManager(&fakeScheduler{}, nil)
	manager2.SetStore(store)
	count, err := manager2.Restore(context.Background())
	if err != nil || count != 0 {
		t.Fatalf("a paused schedule must not re-arm after restart: count=%d err=%v", count, err)
	}
}

func TestCreateScheduleRouteOwnerFromHeader(t *testing.T) {
	store := newFakeScheduleStore()
	app := &App{schedulerMgr: NewSchedulerManager(&fakeScheduler{}, nil)}
	app.schedulerMgr.SetStore(store)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/schedule", app.handleCreateSchedule)
	req := httptest.NewRequest(http.MethodPost, "/api/schedule", strings.NewReader(`{"session_id":"s1","cron_expr":"0 9 * * *","input":"hi"}`))
	req.Header.Set("X-User-ID", "u9")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	var created ScheduleRecord
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.UserID != "u9" {
		t.Fatalf("created record UserID = %q, want u9", created.UserID)
	}
	if sr := store.recs[created.ID]; sr == nil || sr.UserID != "u9" {
		t.Fatalf("the owner must reach the store, got %+v", sr)
	}
}
