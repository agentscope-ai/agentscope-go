package pipeline

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func barrierIdentity(n int) int        { return n }
func barrierSum(a, b int) (int, error) { return a + b, nil }
func barrierNumbers(id string, values ...int) BarrierBranch[int, int] {
	return BarrierBranch[int, int]{ID: id, Run: func(context.Context, int) ([]int, error) { return values, nil }}
}

func ExampleRunBarrier_counter() {
	result, err := RunBarrier(context.Background(), 10, barrierIdentity, barrierSum, []BarrierBranch[int, int]{barrierNumbers("left", 1, 2), barrierNumbers("right", 4)})
	fmt.Println(result.State, result.Committed, err)
	// Output: 17 true <nil>
}

func ExampleRunBarrier_append() {
	branches := []BarrierBranch[[]string, string]{
		{ID: "first", Run: func(context.Context, []string) ([]string, error) { return []string{"a", "b"}, nil }},
		{ID: "second", Run: func(context.Context, []string) ([]string, error) { return []string{"c"}, nil }},
	}
	result, err := RunBarrier(context.Background(), []string{"start"}, slices.Clone[[]string], func(s []string, u string) ([]string, error) { return append(slices.Clone(s), u), nil }, branches)
	fmt.Println(result.State, err)
	// Output: [start a b c] <nil>
}

func TestBarrierOrderAndIsolation(t *testing.T) {
	for _, first := range []string{"left", "right"} {
		done := make(chan struct{})
		type state struct{ items []int }
		initial := state{[]int{9}}
		copies := 0
		clone := func(s state) state { copies++; return state{slices.Clone(s.items)} }
		branch := func(id string, v int) BarrierBranch[state, int] {
			return BarrierBranch[state, int]{ID: id, Run: func(_ context.Context, s state) ([]int, error) {
				if id == first {
					defer close(done)
				} else {
					<-done
				}
				if s.items[0] != 9 {
					t.Error("shared snapshot")
				}
				s.items[0] = v
				return []int{v, v + 1}, nil
			}}
		}
		reduce := func(s state, u int) (state, error) { return state{append(slices.Clone(s.items), u)}, nil }
		result, err := RunBarrier(t.Context(), initial, clone, reduce, []BarrierBranch[state, int]{branch("left", 1), branch("right", 3)})
		if err != nil || !result.Committed || !slices.Equal(result.State.items, []int{9, 1, 2, 3, 4}) || copies != 3 || initial.items[0] != 9 || result.Branches[0].ID != "left" || result.Branches[1].ID != "right" {
			t.Fatalf("%s: %+v, %v", first, result, err)
		}
	}
}

func TestBarrierFailure(t *testing.T) {
	failure := errors.New("failed")
	branches := []BarrierBranch[int, int]{barrierNumbers("a", 1), barrierNumbers("b", 2, 3)}
	reduce := func(s, u int) (int, error) {
		if u == 3 {
			return 0, failure
		}
		return s + u, nil
	}
	r, err := RunBarrier(t.Context(), 7, barrierIdentity, reduce, branches)
	if !errors.Is(err, failure) || !strings.Contains(err.Error(), `"b" update 1`) || r.Committed || r.State != 0 || r.Branches[1].Err != nil {
		t.Fatal(r, err)
	}
	branches[0].Run = func(context.Context, int) ([]int, error) { return []int{4}, failure }
	r, err = RunBarrier(t.Context(), 7, barrierIdentity, func(int, int) (int, error) { t.Fatal("unexpected fold"); return 0, nil }, branches)
	if !errors.Is(err, failure) || r.Committed || r.State != 0 || !errors.Is(r.Branches[0].Err, failure) || !slices.Equal(r.Branches[1].Updates, []int{2, 3}) {
		t.Fatal(r, err)
	}
}

func TestBarrierCancel(t *testing.T) {
	for _, phase := range []string{"start", "clone", "branch", "reduce", "after"} {
		ctx, cancel := context.WithCancel(t.Context())
		stop := func(at string) {
			if phase == at {
				cancel()
			}
		}
		stop("start")
		b := BarrierBranch[int, int]{ID: "a", Run: func(context.Context, int) ([]int, error) { stop("branch"); return []int{1}, nil }}
		r, err := RunBarrier(ctx, 7, func(i int) int { stop("clone"); return i }, func(s, u int) (int, error) { stop("reduce"); return s + u, nil }, []BarrierBranch[int, int]{b})
		cancel()
		if phase == "after" {
			if !r.Committed || r.State != 8 || err != nil {
				t.Fatal(r, err)
			}
		} else if r.Committed || r.State != 0 || !errors.Is(err, context.Canceled) {
			t.Fatal(phase, r, err)
		}
	}
}

func TestBarrierValidation(t *testing.T) {
	b := barrierNumbers("a", 1)
	for _, bs := range [][]BarrierBranch[int, int]{{b, b}, {barrierNumbers("")}, {{ID: "missing"}}} {
		if _, err := RunBarrier(t.Context(), 1, func(int) int { t.Fatal("copied before validation"); return 0 }, barrierSum, bs); err == nil {
			t.Fatal("accepted invalid input")
		}
	}
	if _, err := RunBarrier[int, int](t.Context(), 1, nil, barrierSum, nil); err == nil {
		t.Fatal("accepted nil clone")
	}
	if _, err := RunBarrier[int, int](t.Context(), 1, barrierIdentity, nil, nil); err == nil {
		t.Fatal("accepted nil reducer")
	}
	r, err := RunBarrier(t.Context(), 1, barrierIdentity, barrierSum, nil)
	if err != nil || !r.Committed || r.State != 1 {
		t.Fatal(r, err)
	}
}
