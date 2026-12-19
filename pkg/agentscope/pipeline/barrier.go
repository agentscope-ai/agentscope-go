package pipeline

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

// BarrierBranch computes updates from its own copy of the step-start state.
// Run must respect cancellation and stop mutating returned updates on return.
type BarrierBranch[S, U any] struct {
	ID  string
	Run func(context.Context, S) ([]U, error)
}

// BranchResult keeps execution diagnostics in declaration order, even on failure.
type BranchResult[U any] struct {
	ID      string
	Updates []U
	Err     error
}

// BarrierResult publishes State only when Committed is true.
type BarrierResult[S, U any] struct {
	State     S
	Committed bool
	Branches  []BranchResult[U]
}

// RunBarrier runs all branches concurrently and joins them before folding
// updates in declaration order, then in each branch's update order. Unlike
// optional branches, every branch is required. A failed branch prevents any
// reduction. Reducer errors identify the branch and zero-based update index.
//
// clone must detach nested mutable data from the snapshot and all other copies.
// It runs once per branch and once for the scratch state before launch. Identity
// is sufficient for immutable values. reduce must be pure. These are caller
// contracts. The final cancellation check is the commit point: cancellation
// after it does not revoke the result. An empty barrier commits a copy.
//
// Diagnostics are returned, never logged. External effects are not rolled back.
// This in-process helper provides no retries, persistence or message routing.
func RunBarrier[S, U any](ctx context.Context, snapshot S, clone func(S) S, reduce func(S, U) (S, error), branches []BarrierBranch[S, U]) (BarrierResult[S, U], error) {
	var result BarrierResult[S, U]
	if ctx == nil || clone == nil || reduce == nil {
		return result, errors.New("pipeline: barrier requires context, clone and reducer")
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	seen := make(map[string]bool, len(branches))
	for _, b := range branches {
		if b.ID == "" || b.Run == nil {
			return result, errors.New("pipeline: branch requires ID and Run")
		}
		if seen[b.ID] {
			return result, fmt.Errorf("pipeline: duplicate branch %q", b.ID)
		}
		seen[b.ID] = true
	}
	scratch := clone(snapshot)
	inputs := make([]S, len(branches))
	for i := range branches {
		inputs[i] = clone(snapshot)
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	result.Branches = make([]BranchResult[U], len(branches))
	var wg sync.WaitGroup
	for i, b := range branches {
		wg.Go(func() {
			updates, err := b.Run(ctx, inputs[i])
			result.Branches[i] = BranchResult[U]{ID: b.ID, Updates: updates, Err: err}
		})
	}
	wg.Wait()
	for _, b := range result.Branches {
		if b.Err != nil {
			return result, fmt.Errorf("pipeline: branch %q: %w", b.ID, b.Err)
		}
	}
	for _, b := range result.Branches {
		for j, u := range b.Updates {
			if err := ctx.Err(); err != nil {
				return result, err
			}
			next, err := reduce(scratch, u)
			if err != nil {
				return result, fmt.Errorf("pipeline: reducer for branch %q update %d: %w", b.ID, j, err)
			}
			scratch = next
		}
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	result.State = scratch
	result.Committed = true
	return result, nil
}
