package app

import (
	"context"
	"fmt"
	"time"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/storage"
)

// MissedRunPolicy decides what Restore does with schedule triggers that came
// due while the process was down. A trigger counts as missed when the first
// cron slot after the schedule's last fire (or its creation, if it never fired)
// is already in the past at restore time.
//
// Catch-up (replaying every missed fire) is deliberately not offered: a
// per-minute schedule restored after an hour of downtime would burst dozens of
// chat runs at startup. MissedRunFireOnce covers the practical need with a
// single bounded run.
type MissedRunPolicy string

const (
	// MissedRunSkip is the default: missed triggers are not replayed. A
	// repeating schedule resumes at its next future slot; a one-shot whose
	// slot already passed (RunOnce, or a schedule with no cron expression) is
	// marked "completed" without firing and is not re-armed.
	MissedRunSkip MissedRunPolicy = "skip"
	// MissedRunFireOnce fires a schedule with missed triggers exactly once,
	// immediately on restore. A repeating schedule then resumes its normal
	// chain from that fire; a one-shot completes after it. Schedules with no
	// missed trigger are re-armed at their next future slot regardless.
	MissedRunFireOnce MissedRunPolicy = "fire_once"
)

// SetMissedRunPolicy installs the policy Restore applies to missed triggers.
// The empty value selects the default (MissedRunSkip). An unknown policy is
// rejected and leaves the current setting unchanged. Set it before Restore.
func (m *SchedulerManager) SetMissedRunPolicy(policy MissedRunPolicy) error {
	switch policy {
	case "", MissedRunSkip, MissedRunFireOnce:
	default:
		return fmt.Errorf("scheduler: unknown missed-run policy %q", policy)
	}
	m.mu.Lock()
	m.missedRun = policy
	m.mu.Unlock()
	return nil
}

// missedRunPolicy reads the configured policy, resolving "" to the default.
func (m *SchedulerManager) missedRunPolicy() MissedRunPolicy {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.missedRun == "" {
		return MissedRunSkip
	}
	return m.missedRun
}

// missedTrigger reports whether a persisted schedule has a trigger that came
// due at or before now without firing. Records with neither a last-fire nor a
// creation time carry no anchor, so nothing can be proven missed and they are
// re-armed unchanged (legacy compatibility).
func missedTrigger(rec *storage.ScheduleRecord, now time.Time) bool {
	anchor := rec.LastFireAt
	if anchor.IsZero() {
		anchor = rec.CreatedAt
	}
	if anchor.IsZero() {
		return false
	}
	if rec.CronExpr == "" {
		// A schedule with no cron expression fires once, ~1s after creation.
		return rec.LastFireAt.IsZero() && anchor.Add(time.Second).Before(now)
	}
	parsed, err := parseCronSchedule(rec.CronExpr)
	if err != nil {
		return false
	}
	next, ok := parsed.next(anchor)
	return ok && !next.After(now)
}

// retireMissed records a missed one-shot as completed without firing it, in
// memory and in the store, so later restores do not reconsider it.
func (m *SchedulerManager) retireMissed(ctx context.Context, rec *storage.ScheduleRecord) {
	entry := &scheduleEntry{runOnce: rec.RunOnce, rec: ScheduleRecord{
		ID:         rec.ID,
		UserID:     rec.UserID,
		SessionID:  rec.SessionID,
		CronExpr:   rec.CronExpr,
		Input:      rec.Input,
		Status:     "completed",
		CreatedAt:  rec.CreatedAt,
		LastFireAt: rec.LastFireAt,
	}}
	m.mu.Lock()
	m.records[rec.ID] = entry
	m.mu.Unlock()
	entry.mu.Lock()
	snap := entry.rec
	m.persist(ctx, &snap, rec.RunOnce)
	entry.mu.Unlock()
}
