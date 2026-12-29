package memory

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Summarizer merges a group of duplicate memories into one consolidated
// text. Hosts typically back it with an LLM call; tests and offline jobs
// can inject any deterministic function. It must return non-empty text;
// an error or empty result leaves the group untouched.
type Summarizer func(ctx context.Context, memories []Memory) (string, error)

const (
	defaultConsolidateMaxMemories = 1000
	defaultConsolidateMaxGroups   = 50
)

// ConsolidateOptions configures offline ("dream") consolidation.
type ConsolidateOptions struct {
	// Summarizer merges duplicate groups. nil skips merging entirely
	// (prune-only mode).
	Summarizer Summarizer

	// MaxAge prunes memories older than this duration. 0 disables pruning.
	// Memories with a zero CreatedAt are never pruned (age unknown).
	MaxAge time.Duration

	// Now supplies the clock for staleness checks; nil uses time.Now.
	Now func() time.Time

	// AgentID restricts consolidation to one agent's memories; empty
	// consolidates all of the user's memories. Duplicate groups never
	// span agents.
	AgentID string

	// MaxMemories caps how many listed memories are examined per run
	// (default 1000, applied in the store's List order).
	MaxMemories int

	// MaxGroups caps how many duplicate groups are merged per run
	// (default 50).
	MaxGroups int

	// DryRun reports what would happen without mutating the store.
	DryRun bool
}

// ConsolidationReport counts the work done (or, with DryRun, projected).
// Deleted counts duplicate originals removed by merging; Pruned counts
// stale memories removed; the two are disjoint.
type ConsolidationReport struct {
	Examined        int
	DuplicateGroups int
	Merged          int
	Added           int
	Deleted         int
	Pruned          int
}

// Consolidate runs one bounded offline consolidation pass over the user's
// stored memories (RFC #315 A16 "dream" step): it prunes stale entries and
// merges duplicates — memories whose whitespace-normalized, case-folded
// text matches within the same agent — into a single summarized entry.
//
// Merging is add-then-delete: the summary is added before the originals
// are removed, so a failure mid-group can leave duplicates behind but
// never loses the stored information. Per-item failures are collected and
// returned joined with the report of the work that did complete; a List
// failure or context cancellation aborts the run. Only MemoryStore
// methods are used, so every backend supports consolidation to the extent
// it supports List/Add/Delete (ErrStoreUnsupported propagates).
func Consolidate(ctx context.Context, store MemoryStore, userID string, opts ConsolidateOptions) (ConsolidationReport, error) {
	var report ConsolidationReport
	if store == nil {
		return report, fmt.Errorf("memory: consolidate requires a store")
	}
	if userID == "" {
		return report, fmt.Errorf("memory: consolidate requires a user_id")
	}
	if err := ctx.Err(); err != nil {
		return report, err
	}

	maxMemories := opts.MaxMemories
	if maxMemories <= 0 {
		maxMemories = defaultConsolidateMaxMemories
	}
	maxGroups := opts.MaxGroups
	if maxGroups <= 0 {
		maxGroups = defaultConsolidateMaxGroups
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}

	listed, err := store.List(ctx, userID)
	if err != nil {
		return report, fmt.Errorf("memory: consolidate list: %w", err)
	}
	if len(listed) > maxMemories {
		listed = listed[:maxMemories]
	}
	var scoped []Memory
	for _, mem := range listed {
		if opts.AgentID != "" && mem.AgentID != opts.AgentID {
			continue
		}
		scoped = append(scoped, mem)
	}
	report.Examined = len(scoped)

	var itemErrs []error
	var kept []Memory
	if opts.MaxAge > 0 {
		cutoff := now().Add(-opts.MaxAge)
		for _, mem := range scoped {
			if mem.CreatedAt.IsZero() || !mem.CreatedAt.Before(cutoff) {
				kept = append(kept, mem)
				continue
			}
			if opts.DryRun {
				report.Pruned++
				continue
			}
			if err := ctx.Err(); err != nil {
				return report, errors.Join(append(itemErrs, err)...)
			}
			if err := store.Delete(ctx, mem.ID); err != nil {
				itemErrs = append(itemErrs, fmt.Errorf("memory: prune %q: %w", mem.ID, err))
				kept = append(kept, mem)
				continue
			}
			report.Pruned++
		}
	} else {
		kept = scoped
	}

	groups := make(map[string][]Memory)
	var order []string
	for _, mem := range kept {
		key := consolidateGroupKey(&mem)
		if _, ok := groups[key]; !ok {
			order = append(order, key)
		}
		groups[key] = append(groups[key], mem)
	}

	processed := 0
	for _, key := range order {
		group := groups[key]
		if len(group) < 2 {
			continue
		}
		report.DuplicateGroups++
		if opts.Summarizer == nil || processed >= maxGroups {
			continue
		}
		processed++

		text, err := opts.Summarizer(ctx, group)
		if err != nil {
			itemErrs = append(itemErrs, fmt.Errorf("memory: summarize group of %d: %w", len(group), err))
			continue
		}
		if strings.TrimSpace(text) == "" {
			itemErrs = append(itemErrs, fmt.Errorf("memory: summarizer returned empty text for group of %d", len(group)))
			continue
		}
		if opts.DryRun {
			report.Merged++
			report.Added++
			report.Deleted += len(group)
			continue
		}
		if err := ctx.Err(); err != nil {
			return report, errors.Join(append(itemErrs, err)...)
		}
		if err := store.Add(ctx, text, userID, group[0].AgentID); err != nil {
			itemErrs = append(itemErrs, fmt.Errorf("memory: add consolidated memory: %w", err))
			continue
		}
		report.Added++
		report.Merged++
		for _, mem := range group {
			if err := ctx.Err(); err != nil {
				return report, errors.Join(append(itemErrs, err)...)
			}
			if err := store.Delete(ctx, mem.ID); err != nil {
				itemErrs = append(itemErrs, fmt.Errorf("memory: delete duplicate %q: %w", mem.ID, err))
				continue
			}
			report.Deleted++
		}
	}

	return report, errors.Join(itemErrs...)
}

// consolidateGroupKey groups duplicates by agent plus normalized text.
func consolidateGroupKey(mem *Memory) string {
	return mem.AgentID + "\x00" + strings.ToLower(strings.Join(strings.Fields(mem.Text), " "))
}

// Consolidate runs offline consolidation against the middleware's store
// and user (see Consolidate). It is an offline maintenance entry point,
// not part of the reply path.
func (m *LongTermMemoryMiddleware) Consolidate(ctx context.Context, opts ConsolidateOptions) (ConsolidationReport, error) {
	return Consolidate(ctx, m.cfg.Store, m.cfg.UserID, opts)
}
