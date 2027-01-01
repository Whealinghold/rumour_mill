package logic_test

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/Whealinghold/rumour_mill/logic"
)

// Condition slots used by the exhaustive laws: a nil condition, one that is
// always false and one that is always true. Each call records its index.
const (
	slotNil = iota
	slotFalse
	slotTrue
	slotKinds
)

// slotConds builds conditions from kinds and a shared call recorder.
func slotConds(kinds []int, calls *[]int) []logic.Condition[int] {
	cs := make([]logic.Condition[int], len(kinds))
	for i, k := range kinds {
		switch k {
		case slotFalse:
			cs[i] = func(int) bool { *calls = append(*calls, i); return false }
		case slotTrue:
			cs[i] = func(int) bool { *calls = append(*calls, i); return true }
		}
	}
	return cs
}

// eachKinds calls f with every vector of condition kinds of length 0..maxLen.
func eachKinds(maxLen int, f func(kinds []int)) {
	var rec func(prefix []int)
	rec = func(prefix []int) {
		f(slices.Clone(prefix))
		if len(prefix) == maxLen {
			return
		}
		for k := range slotKinds {
			rec(append(prefix, k))
		}
	}
	rec(nil)
}

func TestLaw_L41_CombinatorsAreTotalAndShortCircuit(t *testing.T) {
	cases := 0
	eachKinds(5, func(kinds []int) {
		cases++
		name := fmt.Sprint(kinds)

		// All: true unless a non-nil condition is false; stops at the first false.
		var calls []int
		wantAll, wantAllCalls := true, []int{}
		for i, k := range kinds {
			if k == slotNil {
				continue
			}
			wantAllCalls = append(wantAllCalls, i)
			if k == slotFalse {
				wantAll = false
				break
			}
		}
		if got := logic.All(slotConds(kinds, &calls)...)(0); got != wantAll {
			t.Errorf("All%s = %v, want %v", name, got, wantAll)
		}
		if !slices.Equal(calls, wantAllCalls) {
			t.Errorf("All%s evaluated %v, want %v (left to right, stop at first false)", name, calls, wantAllCalls)
		}

		// Any: a nil counts as true and, like a true, ends the evaluation.
		calls = nil
		wantAny, wantAnyCalls := false, []int{}
		for i, k := range kinds {
			if k == slotNil {
				wantAny = true
				break
			}
			wantAnyCalls = append(wantAnyCalls, i)
			if k == slotTrue {
				wantAny = true
				break
			}
		}
		if got := logic.Any(slotConds(kinds, &calls)...)(0); got != wantAny {
			t.Errorf("Any%s = %v, want %v", name, got, wantAny)
		}
		if !slices.Equal(calls, wantAnyCalls) {
			t.Errorf("Any%s evaluated %v, want %v (left to right, stop at first true or nil)", name, calls, wantAnyCalls)
		}

		// A combinator is pure: evaluating it twice gives the same answer.
		calls = nil
		all, anyC := logic.All(slotConds(kinds, &calls)...), logic.Any(slotConds(kinds, &calls)...)
		if all(7) != all(7) || anyC(7) != anyC(7) {
			t.Errorf("%s: combinator answers changed between calls", name)
		}
	})
	if cases < 300 {
		t.Fatalf("only %d vectors generated", cases)
	}

	t.Run("empty and nil", func(t *testing.T) {
		if !logic.All[int]()(0) {
			t.Error("All() must be true")
		}
		if logic.Any[int]()(0) {
			t.Error("Any() must be false")
		}
		if logic.Not[int](nil)(0) {
			t.Error("Not(nil) must be false")
		}
		if !logic.Not(logic.Not[int](nil))(0) {
			t.Error("Not(Not(nil)) must be true: nil is always true")
		}
	})

	t.Run("all with a nil alone is true and any with a nil alone is true", func(t *testing.T) {
		if !logic.All[int](nil)(0) || !logic.Any[int](nil)(0) {
			t.Error("a lone nil must count as true in both")
		}
	})
}

func TestLaw_L41_DeMorganForNonNilConditions(t *testing.T) {
	// Exhaustive over vectors of 0..5 non-nil conditions, each true or false,
	// evaluated on a context the conditions read.
	for n := range 6 {
		for mask := range 1 << n {
			cs := make([]logic.Condition[int], n)
			negs := make([]logic.Condition[int], n)
			for i := range n {
				want := mask&(1<<i) != 0
				cs[i] = func(int) bool { return want }
				negs[i] = logic.Not(cs[i])
			}
			if got, want := logic.Not(logic.All(cs...))(0), logic.Any(negs...)(0); got != want {
				t.Errorf("n=%d mask=%b: Not(All) = %v, Any(Not) = %v", n, mask, got, want)
			}
			if got, want := logic.Not(logic.Any(cs...))(0), logic.All(negs...)(0); got != want {
				t.Errorf("n=%d mask=%b: Not(Any) = %v, All(Not) = %v", n, mask, got, want)
			}
			if got, want := logic.Not(logic.Not(logic.All(cs...)))(0), logic.All(cs...)(0); got != want {
				t.Errorf("n=%d mask=%b: double negation changed All", n, mask)
			}
		}
	}
}

func TestLaw_L41_ConditionsSeeTheContext(t *testing.T) {
	// Combinators pass ctx through unchanged to every condition they call.
	for ctx := -3; ctx <= 3; ctx++ {
		var seen []int
		rec := func(c int) bool { seen = append(seen, c); return true }
		logic.All(rec, rec, logic.Not(func(c int) bool { seen = append(seen, c); return false }))(ctx)
		if !slices.Equal(seen, []int{ctx, ctx, ctx}) {
			t.Errorf("ctx %d: conditions saw %v", ctx, seen)
		}
	}
}

// Action slots for Sequence: nil, succeeds, fails with errA, fails with errB.
const (
	actNil = iota
	actOK
	actA
	actB
	actKinds
)

var (
	errA = errors.New("a failed")
	errB = errors.New("b failed")
)

func slotActions(kinds []int, calls *[]int) []logic.Action[int] {
	as := make([]logic.Action[int], len(kinds))
	for i, k := range kinds {
		var err error
		switch k {
		case actNil:
			continue
		case actA:
			err = errA
		case actB:
			err = errB
		}
		as[i] = func(int) error { *calls = append(*calls, i); return err }
	}
	return as
}

func TestLaw_L42_SequenceReturnsFirstErrorItselfAndStops(t *testing.T) {
	var rec func(prefix []int)
	cases := 0
	check := func(kinds []int) {
		cases++
		var calls []int
		got := logic.Sequence(slotActions(kinds, &calls)...)(0)

		var want error
		wantCalls := []int{}
		for i, k := range kinds {
			if k == actNil {
				continue // a nil action is skipped, not an error
			}
			wantCalls = append(wantCalls, i)
			if k == actA || k == actB {
				want = map[int]error{actA: errA, actB: errB}[k]
				break
			}
		}
		if got != want { // identity, not just errors.Is: the error is returned as is
			t.Errorf("Sequence%v = %v, want the very error %v", kinds, got, want)
		}
		if want != nil && !errors.Is(got, want) {
			t.Errorf("Sequence%v: errors.Is failed for %v", kinds, want)
		}
		if !slices.Equal(calls, wantCalls) {
			t.Errorf("Sequence%v ran %v, want %v (in order, stop after the first error)", kinds, calls, wantCalls)
		}
	}
	rec = func(prefix []int) {
		check(slices.Clone(prefix))
		if len(prefix) == 4 {
			return
		}
		for k := range actKinds {
			rec(append(prefix, k))
		}
	}
	rec(nil)
	if cases < 340 {
		t.Fatalf("only %d vectors generated", cases)
	}
	if err := logic.Sequence[int]()(0); err != nil {
		t.Errorf("Sequence() = %v, want nil", err)
	}
}

func TestLaw_L42_SequenceWrappedErrorStaysWrapped(t *testing.T) {
	wrapped := fmt.Errorf("layer: %w", errA)
	got := logic.Sequence(func(int) error { return wrapped })(0)
	if got != wrapped || !errors.Is(got, errA) {
		t.Errorf("got %v, want the wrapped error returned unchanged", got)
	}
}

func TestLaw_L42_IfBranches(t *testing.T) {
	type branch int
	const (
		none branch = iota // nil action
		ok                 // succeeds
		fail               // returns errA
	)
	mk := func(b branch, name string, ran *[]string) logic.Action[int] {
		switch b {
		case ok:
			return func(int) error { *ran = append(*ran, name); return nil }
		case fail:
			return func(int) error { *ran = append(*ran, name); return errA }
		}
		return nil
	}
	for _, cond := range []string{"nil", "true", "false"} {
		for _, tb := range []branch{none, ok, fail} {
			for _, eb := range []branch{none, ok, fail} {
				var ran []string
				var c logic.Condition[int]
				switch cond {
				case "true":
					c = func(int) bool { return true }
				case "false":
					c = func(int) bool { return false }
				}
				err := logic.If(c, mk(tb, "then", &ran), mk(eb, "else", &ran))(0)

				takeThen := cond != "false" // a nil condition takes then
				wantBranch, wantName := eb, "else"
				if takeThen {
					wantBranch, wantName = tb, "then"
				}
				var wantRan []string
				var wantErr error
				switch wantBranch {
				case ok:
					wantRan = []string{wantName}
				case fail:
					wantRan, wantErr = []string{wantName}, errA
				}
				if !slices.Equal(ran, wantRan) || err != wantErr {
					t.Errorf("If(%s, then=%d, else=%d): ran %v err %v, want ran %v err %v", cond, tb, eb, ran, err, wantRan, wantErr)
				}
			}
		}
	}
}

func TestLaw_L42_IfEvaluatesConditionOnceWithTheContext(t *testing.T) {
	for ctx := range 4 {
		calls := 0
		cond := func(c int) bool { calls++; return c%2 == 0 }
		var ran string
		err := logic.If(cond,
			func(c int) error { ran = fmt.Sprint("then", c); return nil },
			func(c int) error { ran = fmt.Sprint("else", c); return nil })(ctx)
		want := fmt.Sprint("else", ctx)
		if ctx%2 == 0 {
			want = fmt.Sprint("then", ctx)
		}
		if err != nil || calls != 1 || ran != want {
			t.Errorf("ctx %d: err=%v calls=%d ran=%q, want %q once", ctx, err, calls, ran, want)
		}
	}
}
