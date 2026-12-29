package app

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/storage"
)

type chatCallLog struct {
	mu    sync.Mutex
	calls []string
}

func (log *chatCallLog) fn(_ context.Context, sessionID, input string) error {
	log.mu.Lock()
	defer log.mu.Unlock()
	log.calls = append(log.calls, sessionID+":"+input)
	return nil
}

func (log *chatCallLog) count() int {
	log.mu.Lock()
	defer log.mu.Unlock()
	return len(log.calls)
}

func TestMissedRunDefaultSkipRepeatingResumesFuture(t *testing.T) {
	store := newFakeScheduleStore()
	now := time.Now()
	store.recs["rep-1"] = &storage.ScheduleRecord{
		ID: "rep-1", SessionID: "s1", CronExpr: "* * * * *", Input: "hi", Status: "active",
		CreatedAt: now.Add(-3 * time.Hour), LastFireAt: now.Add(-2 * time.Hour),
	}
	fs := &fakeScheduler{}
	manager := NewSchedulerManager(fs, nil)
	log := &chatCallLog{}
	manager.setChatFn(log.fn)
	manager.SetStore(store)
	count, err := manager.Restore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if count != 1 || len(fs.tasks) != 1 {
		t.Fatalf("restored=%d tasks=%d, want 1/1", count, len(fs.tasks))
	}
	if !fs.tasks[0].RunAt.After(now) {
		t.Fatalf("default skip must resume at a future slot, got %v", fs.tasks[0].RunAt)
	}
	if log.count() != 0 {
		t.Fatal("default skip must not replay missed fires")
	}
}

func TestMissedRunFireOnceRepeating(t *testing.T) {
	store := newFakeScheduleStore()
	now := time.Now()
	store.recs["rep-1"] = &storage.ScheduleRecord{
		ID: "rep-1", SessionID: "s1", CronExpr: "* * * * *", Input: "hi", Status: "active",
		CreatedAt: now.Add(-3 * time.Hour), LastFireAt: now.Add(-2 * time.Hour),
	}
	fs := &fakeScheduler{}
	manager := NewSchedulerManager(fs, nil)
	log := &chatCallLog{}
	manager.setChatFn(log.fn)
	manager.SetStore(store)
	if err := manager.SetMissedRunPolicy(MissedRunFireOnce); err != nil {
		t.Fatal(err)
	}
	count, err := manager.Restore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if count != 1 || len(fs.tasks) != 1 {
		t.Fatalf("restored=%d tasks=%d, want 1/1", count, len(fs.tasks))
	}
	if fs.tasks[0].RunAt.After(time.Now().Add(time.Second)) {
		t.Fatalf("fire_once must arm the missed schedule immediately, got %v", fs.tasks[0].RunAt)
	}
	if err := fs.fns[0](context.Background(), fs.tasks[0]); err != nil {
		t.Fatal(err)
	}
	if log.count() != 1 {
		t.Fatalf("fire_once must run exactly once, got %d", log.count())
	}
	if len(fs.tasks) != 2 || !fs.tasks[1].RunAt.After(time.Now()) {
		t.Fatalf("repeating schedule must resume its chain at a future slot: %+v", fs.tasks)
	}
	rec, ok := manager.Get("rep-1")
	if !ok || rec.LastFireAt.IsZero() || rec.Status != "active" {
		t.Fatalf("record must stay active with a fire timestamp: %+v", rec)
	}
}

func TestMissedRunFireOnceNotMissedStaysFuture(t *testing.T) {
	store := newFakeScheduleStore()
	now := time.Now()
	store.recs["rep-2"] = &storage.ScheduleRecord{
		ID: "rep-2", SessionID: "s1", CronExpr: "0 * * * *", Input: "hi", Status: "active",
		CreatedAt: now.Add(-3 * time.Hour), LastFireAt: now.Add(-time.Minute),
	}
	fs := &fakeScheduler{}
	manager := NewSchedulerManager(fs, nil)
	manager.SetStore(store)
	if err := manager.SetMissedRunPolicy(MissedRunFireOnce); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(fs.tasks) != 1 || !fs.tasks[0].RunAt.After(now) {
		t.Fatalf("no missed trigger means a normal future re-arm: %+v", fs.tasks)
	}
}

func TestMissedRunSkipRetiresMissedRunOnce(t *testing.T) {
	store := newFakeScheduleStore()
	store.recs["once-missed"] = &storage.ScheduleRecord{
		ID: "once-missed", SessionID: "s1", CronExpr: "* * * * *", Input: "hi",
		Status: "active", RunOnce: true, CreatedAt: time.Now().Add(-2 * time.Hour),
	}
	fs := &fakeScheduler{}
	manager := NewSchedulerManager(fs, nil)
	manager.SetStore(store)
	count, err := manager.Restore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if count != 0 || len(fs.tasks) != 0 {
		t.Fatalf("missed one-shot must be retired by default, restored=%d tasks=%d", count, len(fs.tasks))
	}
	rec, ok := manager.Get("once-missed")
	if !ok || rec.Status != "completed" {
		t.Fatalf("missed one-shot must be recorded completed, got %+v (ok=%v)", rec, ok)
	}
	if sr := store.recs["once-missed"]; sr == nil || sr.Status != "completed" {
		t.Fatalf("retirement must be persisted, got %+v", sr)
	}
}

func TestMissedRunFireOnceRunOnce(t *testing.T) {
	store := newFakeScheduleStore()
	store.recs["once-1"] = &storage.ScheduleRecord{
		ID: "once-1", SessionID: "s1", CronExpr: "* * * * *", Input: "hi",
		Status: "active", RunOnce: true,
		CreatedAt: time.Now().Add(-3 * time.Hour), LastFireAt: time.Now().Add(-2 * time.Hour),
	}
	fs := &fakeScheduler{}
	manager := NewSchedulerManager(fs, nil)
	log := &chatCallLog{}
	manager.setChatFn(log.fn)
	manager.SetStore(store)
	if err := manager.SetMissedRunPolicy(MissedRunFireOnce); err != nil {
		t.Fatal(err)
	}
	count, err := manager.Restore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if count != 1 || len(fs.tasks) != 1 {
		t.Fatalf("restored=%d tasks=%d, want 1/1", count, len(fs.tasks))
	}
	if fs.tasks[0].RunAt.After(time.Now().Add(time.Second)) {
		t.Fatalf("missed one-shot must fire immediately, got %v", fs.tasks[0].RunAt)
	}
	if err := fs.fns[0](context.Background(), fs.tasks[0]); err != nil {
		t.Fatal(err)
	}
	if log.count() != 1 {
		t.Fatalf("one-shot must fire exactly once, got %d", log.count())
	}
	if len(fs.tasks) != 1 {
		t.Fatal("one-shot must not re-arm")
	}
	rec, ok := manager.Get("once-1")
	if !ok || rec.Status != "completed" {
		t.Fatalf("one-shot must complete after its fire: %+v", rec)
	}
	if sr := store.recs["once-1"]; sr == nil || sr.Status != "completed" || sr.LastFireAt.IsZero() {
		t.Fatalf("completion must be persisted with the fire time: %+v", sr)
	}
}

func TestMissedRunNoCronOneShot(t *testing.T) {
	t.Run("skip retires", func(t *testing.T) {
		store := newFakeScheduleStore()
		store.recs["plain-1"] = &storage.ScheduleRecord{
			ID: "plain-1", SessionID: "s1", Input: "hi", Status: "active", RunOnce: true,
			CreatedAt: time.Now().Add(-time.Hour),
		}
		fs := &fakeScheduler{}
		manager := NewSchedulerManager(fs, nil)
		manager.SetStore(store)
		count, err := manager.Restore(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if count != 0 || len(fs.tasks) != 0 {
			t.Fatalf("missed plain one-shot must be retired, restored=%d tasks=%d", count, len(fs.tasks))
		}
		rec, ok := manager.Get("plain-1")
		if !ok || rec.Status != "completed" {
			t.Fatalf("retired one-shot must be completed: %+v", rec)
		}
	})
	t.Run("fire_once fires", func(t *testing.T) {
		store := newFakeScheduleStore()
		store.recs["plain-2"] = &storage.ScheduleRecord{
			ID: "plain-2", SessionID: "s1", Input: "hi", Status: "active",
			CreatedAt: time.Now().Add(-time.Hour),
		}
		fs := &fakeScheduler{}
		manager := NewSchedulerManager(fs, nil)
		log := &chatCallLog{}
		manager.setChatFn(log.fn)
		manager.SetStore(store)
		if err := manager.SetMissedRunPolicy(MissedRunFireOnce); err != nil {
			t.Fatal(err)
		}
		if _, err := manager.Restore(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(fs.tasks) != 1 {
			t.Fatalf("plain one-shot must be armed once, got %d", len(fs.tasks))
		}
		if err := fs.fns[0](context.Background(), fs.tasks[0]); err != nil {
			t.Fatal(err)
		}
		if log.count() != 1 {
			t.Fatalf("plain one-shot must fire exactly once, got %d", log.count())
		}
	})
}

func TestMissedRunLegacyNoAnchorReArms(t *testing.T) {
	store := newFakeScheduleStore()
	store.recs["legacy-1"] = &storage.ScheduleRecord{
		ID: "legacy-1", SessionID: "s1", CronExpr: "0 9 * * *", Input: "hi", Status: "active",
	}
	fs := &fakeScheduler{}
	manager := NewSchedulerManager(fs, nil)
	manager.SetStore(store)
	count, err := manager.Restore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if count != 1 || len(fs.tasks) != 1 || !fs.tasks[0].RunAt.After(time.Now()) {
		t.Fatalf("legacy record without an anchor must re-arm unchanged: count=%d tasks=%+v", count, fs.tasks)
	}
}

func TestMissedRunRestorePreservesLastFireAt(t *testing.T) {
	store := newFakeScheduleStore()
	lastFire := time.Now().Add(-time.Minute).Truncate(time.Millisecond)
	store.recs["rep-3"] = &storage.ScheduleRecord{
		ID: "rep-3", SessionID: "s1", CronExpr: "0 * * * *", Input: "hi", Status: "active",
		CreatedAt: time.Now().Add(-3 * time.Hour), LastFireAt: lastFire,
	}
	manager := NewSchedulerManager(&fakeScheduler{}, nil)
	manager.SetStore(store)
	if _, err := manager.Restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	rec, ok := manager.Get("rep-3")
	if !ok || !rec.LastFireAt.Equal(lastFire) {
		t.Fatalf("LastFireAt not carried into the restored record: %+v", rec)
	}
	if sr := store.recs["rep-3"]; sr == nil || !sr.LastFireAt.Equal(lastFire) {
		t.Fatalf("LastFireAt not preserved in the store: %+v", sr)
	}
}

func TestSetMissedRunPolicyRejectsUnknown(t *testing.T) {
	manager := NewSchedulerManager(&fakeScheduler{}, nil)
	if err := manager.SetMissedRunPolicy(MissedRunFireOnce); err != nil {
		t.Fatal(err)
	}
	if err := manager.SetMissedRunPolicy("catch_up"); err == nil {
		t.Fatal("unknown policy must be rejected")
	}
	if got := manager.missedRunPolicy(); got != MissedRunFireOnce {
		t.Fatalf("rejected policy must leave the setting unchanged, got %q", got)
	}
	if err := manager.SetMissedRunPolicy(""); err != nil {
		t.Fatal(err)
	}
	if got := manager.missedRunPolicy(); got != MissedRunSkip {
		t.Fatalf("empty policy must resolve to the default skip, got %q", got)
	}
}

func TestSetMissedRunPolicyConcurrent(t *testing.T) {
	manager := NewSchedulerManager(&fakeScheduler{}, nil)
	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for attempt := 0; attempt < 50; attempt++ {
				policy := MissedRunSkip
				if worker%2 == 0 {
					policy = MissedRunFireOnce
				}
				if err := manager.SetMissedRunPolicy(policy); err != nil {
					t.Errorf("valid policy rejected: %v", err)
					return
				}
				_ = manager.missedRunPolicy()
			}
		}(worker)
	}
	wg.Wait()
}

func TestMissedTriggerBoundary(t *testing.T) {
	base := time.Now().Truncate(time.Minute)
	cronRec := &storage.ScheduleRecord{
		CronExpr: "* * * * *", Status: "active",
		CreatedAt: base.Add(-2 * time.Minute), LastFireAt: base.Add(-time.Minute),
	}
	if !missedTrigger(cronRec, base) {
		t.Fatal("a slot exactly at now must count as missed")
	}
	if missedTrigger(cronRec, base.Add(-time.Microsecond)) {
		t.Fatal("a slot after now must not count as missed")
	}
	plain := &storage.ScheduleRecord{Status: "active", CreatedAt: base.Add(-time.Second)}
	if missedTrigger(plain, base) {
		t.Fatal("plain one-shot due exactly at now must not count as missed yet")
	}
	if !missedTrigger(plain, base.Add(time.Microsecond)) {
		t.Fatal("plain one-shot past its due time must count as missed")
	}
	fired := *plain
	fired.LastFireAt = base
	if missedTrigger(&fired, base.Add(time.Hour)) {
		t.Fatal("a fired one-shot must not count as missed")
	}
	bad := &storage.ScheduleRecord{CronExpr: "not a cron", Status: "active", CreatedAt: base.Add(-time.Hour)}
	if missedTrigger(bad, base) {
		t.Fatal("unparseable expression must not count as missed")
	}
}

func TestSchedulerFirePersistsLastFireAt(t *testing.T) {
	fs := &fakeScheduler{}
	manager := NewSchedulerManager(fs, nil)
	log := &chatCallLog{}
	manager.setChatFn(log.fn)
	store := newFakeScheduleStore()
	manager.SetStore(store)
	before := time.Now()
	rec, err := manager.Create(context.Background(), CreateScheduleRequest{
		SessionID: "s1", CronExpr: "* * * * *", Input: "hi",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := fs.fns[0](context.Background(), fs.tasks[0]); err != nil {
		t.Fatal(err)
	}
	sr := store.recs[rec.ID]
	if sr == nil || sr.LastFireAt.Before(before) {
		t.Fatalf("fire must persist LastFireAt, got %+v", sr)
	}
	got, ok := manager.Get(rec.ID)
	if !ok || got.LastFireAt.Before(before) || got.Status != "active" {
		t.Fatalf("in-memory record must track the fire: %+v", got)
	}
}

type gatedScheduleStore struct {
	*fakeScheduleStore
	armed   bool
	entered chan struct{}
	release chan struct{}
	mu      sync.Mutex
}

func (store *gatedScheduleStore) SaveSchedule(ctx context.Context, rec *storage.ScheduleRecord) error {
	store.mu.Lock()
	armed := store.armed
	store.mu.Unlock()
	if armed {
		store.entered <- struct{}{}
		<-store.release
	}
	return store.fakeScheduleStore.SaveSchedule(ctx, rec)
}

func (store *gatedScheduleStore) arm() {
	store.mu.Lock()
	store.armed = true
	store.mu.Unlock()
}

func TestSchedulerCancelDuringFirePersistNoResurrect(t *testing.T) {
	fs := &fakeScheduler{}
	manager := NewSchedulerManager(fs, nil)
	manager.setChatFn((&chatCallLog{}).fn)
	store := &gatedScheduleStore{
		fakeScheduleStore: newFakeScheduleStore(),
		entered:           make(chan struct{}, 1),
		release:           make(chan struct{}),
	}
	manager.SetStore(store)
	rec, err := manager.Create(context.Background(), CreateScheduleRequest{
		SessionID: "s1", CronExpr: "* * * * *", Input: "hi",
	})
	if err != nil {
		t.Fatal(err)
	}
	store.arm()

	fireDone := make(chan error, 1)
	go func() { fireDone <- fs.fns[0](context.Background(), fs.tasks[0]) }()
	select {
	case <-store.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("fire never reached the persist")
	}

	cancelDone := make(chan error, 1)
	go func() { cancelDone <- manager.Cancel(context.Background(), rec.ID) }()
	time.Sleep(100 * time.Millisecond)
	close(store.release)

	if err := <-fireDone; err != nil {
		t.Fatal(err)
	}
	if err := <-cancelDone; err != nil {
		t.Fatal(err)
	}
	if _, ok := store.recs[rec.ID]; ok {
		t.Fatal("a fire persist racing Cancel must not resurrect the deleted record")
	}
	if got, ok := manager.Get(rec.ID); !ok || got.Status != "canceled" {
		t.Fatalf("record must be canceled: %+v", got)
	}
}

func TestScheduleRecordLastFireAtJSON(t *testing.T) {
	zero, err := json.Marshal(&storage.ScheduleRecord{ID: "x", Status: "active"})
	if err != nil {
		t.Fatal(err)
	}
	var zeroBack storage.ScheduleRecord
	if err := json.Unmarshal(zero, &zeroBack); err != nil {
		t.Fatal(err)
	}
	if !zeroBack.LastFireAt.IsZero() {
		t.Fatalf("unset LastFireAt must round-trip as zero: %v", zeroBack.LastFireAt)
	}
	ts := time.Now().Truncate(time.Millisecond)
	data, err := json.Marshal(&storage.ScheduleRecord{ID: "x", Status: "active", LastFireAt: ts})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "last_fire_at") {
		t.Fatalf("set LastFireAt must be serialized: %s", data)
	}
	var back storage.ScheduleRecord
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if !back.LastFireAt.Equal(ts) {
		t.Fatalf("LastFireAt must round-trip: %v vs %v", back.LastFireAt, ts)
	}
}
