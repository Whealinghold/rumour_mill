package lawtest

import (
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// fakeT records what the runner reports so failing laws can be asserted on.
type fakeT struct {
	testing.TB
	logs, errs []string
	fatal      bool
}

func (f *fakeT) Helper()      {}
func (f *fakeT) Name() string { return "TestToy/sub" }
func (f *fakeT) Logf(format string, a ...any) {
	f.logs = append(f.logs, fmt.Sprintf(format, a...))
}
func (f *fakeT) Errorf(format string, a ...any) { f.errs = append(f.errs, fmt.Sprintf(format, a...)) }
func (f *fakeT) Fatalf(format string, a ...any) {
	f.fatal = true
	f.errs = append(f.errs, fmt.Sprintf(format, a...))
}

// counter is a toy system that breaks on its third Inc.
type counter struct{ n int }

func counterLaw(limit int) Law[*counter] {
	return Law[*counter]{
		Name:  "counter",
		Setup: func(*rand.Rand) *counter { return &counter{} },
		Actions: []Action[*counter]{
			{Name: "Inc", Weight: 1, Run: func(c *counter, r *rand.Rand) (string, error) {
				c.n++
				return "Inc()", nil
			}},
			{Name: "Noop", Weight: 3, Run: func(c *counter, r *rand.Rand) (string, error) {
				return fmt.Sprintf("Noop(%d)", r.Intn(10)), nil
			}},
		},
		Invariants: []func(*counter) error{func(c *counter) error {
			if c.n >= limit {
				return fmt.Errorf("counter reached %d", c.n)
			}
			return nil
		}},
	}
}

func TestBrokenSystemIsCaughtAndShrunkToMinimum(t *testing.T) {
	ft := &fakeT{}
	run(ft, counterLaw(3))
	if len(ft.errs) != 1 {
		t.Fatalf("want one failure report, got %v", ft.errs)
	}
	rep := ft.errs[0]
	if !strings.Contains(rep, "minimal sequence (3 steps)") {
		t.Errorf("not minimal:\n%s", rep)
	}
	if strings.Contains(rep, "Noop") || strings.Count(rep, "Inc()") != 3 {
		t.Errorf("want exactly three Inc and no Noop:\n%s", rep)
	}
	for _, want := range []string{"seed: ", "counter reached 3", "after step 3", "replay: LAW_SEED="} {
		if !strings.Contains(rep, want) {
			t.Errorf("report lacks %q:\n%s", want, rep)
		}
	}
	if !strings.Contains(rep, "-run '^TestToy$/^sub$'") {
		t.Errorf("replay command has wrong -run pattern:\n%s", rep)
	}
}

func TestReplayBySeedReproduces(t *testing.T) {
	ft := &fakeT{}
	run(ft, counterLaw(3))
	var seed string
	for _, l := range strings.Split(ft.errs[0], "\n") {
		if s, ok := strings.CutPrefix(l, "seed: "); ok {
			seed = s
		}
	}
	t.Setenv("LAW_SEED", seed)
	replay := &fakeT{}
	run(replay, counterLaw(3))
	if len(replay.errs) != 1 || replay.errs[0] != ft.errs[0] {
		t.Errorf("replay differs:\n%v\nvs\n%v", replay.errs, ft.errs)
	}
	t.Setenv("LAW_SEED", "1")
	one := &fakeT{}
	run(one, counterLaw(1000))
	if !hasLog(one, "1 sequences") {
		t.Errorf("LAW_SEED must run exactly one sequence: %v", one.logs)
	}
}

func TestRunsEnvOverridesOption(t *testing.T) {
	t.Setenv("LAW_RUNS", "7")
	ft := &fakeT{}
	run(ft, counterLaw(1000), WithRuns(50))
	if !hasLog(ft, "7 sequences") {
		t.Errorf("want 7 sequences: %v", ft.logs)
	}
}

func TestVacuousLawFailsMinSteps(t *testing.T) {
	law := Law[*counter]{
		Name:  "vacuous",
		Setup: func(*rand.Rand) *counter { return &counter{} },
		Actions: []Action[*counter]{{Name: "Never", Weight: 1, Run: func(*counter, *rand.Rand) (string, error) {
			return "", fmt.Errorf("not applicable: %w", ErrSkip)
		}}},
	}
	ft := &fakeT{}
	run(ft, law)
	if len(ft.errs) != 0 {
		t.Fatalf("without WithMinSteps a skipping law passes: %v", ft.errs)
	}
	ft = &fakeT{}
	run(ft, law, WithMinSteps(1))
	if len(ft.errs) != 1 || !strings.Contains(ft.errs[0], "vacuous") {
		t.Errorf("want vacuity failure, got %v", ft.errs)
	}
	if !hasLog(ft, "Never: 0 calls, ") {
		t.Errorf("per-action counts not logged: %v", ft.logs)
	}
}

func TestSkipIsNotAStepOrFailure(t *testing.T) {
	law := counterLaw(1000)
	law.Actions = append(law.Actions, Action[*counter]{Name: "Skip", Weight: 5, Run: func(*counter, *rand.Rand) (string, error) {
		return "", ErrSkip
	}})
	ft := &fakeT{}
	run(ft, law, WithMinSteps(1))
	if len(ft.errs) != 0 {
		t.Errorf("skips must not fail: %v", ft.errs)
	}
}

func TestDeterminism(t *testing.T) {
	law := counterLaw(1000)
	a, b := generate(law, 42, DefaultMaxLen), generate(law, 42, DefaultMaxLen)
	if fmt.Sprint(a) != fmt.Sprint(b) {
		t.Errorf("same seed, different plan:\n%v\n%v", a, b)
	}
	if fmt.Sprint(a) == fmt.Sprint(generate(law, 43, DefaultMaxLen)) {
		t.Error("different seeds gave the same plan")
	}
	oa, ob := execute(law, a), execute(law, b)
	if fmt.Sprint(oa.descs) != fmt.Sprint(ob.descs) {
		t.Errorf("same plan, different descriptions")
	}
	if deriveSeed(1, 0) == deriveSeed(1, 1) || deriveSeed(1, 0) == deriveSeed(2, 0) {
		t.Error("derived seeds collide")
	}
}

func TestShrinkingKeepsSeedDependentArguments(t *testing.T) {
	// Fails only when Add is called with an even value after any Add(odd);
	// the arguments come from the step RNG, so removing other steps must not change them.
	type box struct{ sawOdd bool }
	law := Law[*box]{
		Name:  "args",
		Setup: func(*rand.Rand) *box { return &box{} },
		Actions: []Action[*box]{
			{Name: "Add", Weight: 1, Run: func(b *box, r *rand.Rand) (string, error) {
				v := r.Intn(100)
				if v%2 == 0 && b.sawOdd {
					return fmt.Sprintf("Add(%d)", v), errors.New("even after odd")
				}
				b.sawOdd = b.sawOdd || v%2 == 1
				return fmt.Sprintf("Add(%d)", v), nil
			}},
			{Name: "Other", Weight: 2, Run: func(*box, *rand.Rand) (string, error) { return "Other()", nil }},
		},
	}
	ft := &fakeT{}
	run(ft, law)
	if len(ft.errs) != 1 || !strings.Contains(ft.errs[0], "minimal sequence (2 steps)") || strings.Contains(ft.errs[0], "Other") {
		t.Errorf("want a 2-step all-Add sequence: %v", ft.errs)
	}
}

func TestCheckFinalAndPanicAndSetupInvariant(t *testing.T) {
	law := counterLaw(1000)
	law.CheckFinal = func(c *counter) error { return errors.New("final broke") }
	ft := &fakeT{}
	run(ft, law)
	if len(ft.errs) != 1 || !strings.Contains(ft.errs[0], "in CheckFinal") || !strings.Contains(ft.errs[0], "(0 steps)") {
		t.Errorf("CheckFinal failure should shrink to zero steps: %v", ft.errs)
	}
	law = counterLaw(1000)
	law.Actions[0].Run = func(*counter, *rand.Rand) (string, error) { panic("boom") }
	ft = &fakeT{}
	run(ft, law)
	if len(ft.errs) != 1 || !strings.Contains(ft.errs[0], "panic: boom") {
		t.Errorf("panic must be reported as a failure: %v", ft.errs)
	}
}

func TestInvalidLawIsRejected(t *testing.T) {
	ft := &fakeT{}
	run(ft, Law[*counter]{Name: "empty"})
	if !ft.fatal {
		t.Error("a law without Setup and Actions must be rejected")
	}
	law := counterLaw(3)
	law.Actions[0].Weight = 0
	ft = &fakeT{}
	run(ft, law)
	if !ft.fatal {
		t.Error("a zero Weight must be rejected")
	}
}

func TestHelpersAndRealTRun(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	seen := map[string]bool{}
	for range 100 {
		seen[Pick(r, []string{"a", "b", "c"})] = true
	}
	if len(seen) != 3 {
		t.Errorf("Pick did not reach every element: %v", seen)
	}
	if Chance(r, 0) || !Chance(r, 1) {
		t.Error("Chance(0) must be false and Chance(1) true")
	}
	Run(t, counterLaw(1000), WithRuns(5), WithMaxLen(5), WithBaseSeed(9), WithMinSteps(5))
}

func hasLog(f *fakeT, sub string) bool {
	for _, l := range f.logs {
		if strings.Contains(l, sub) {
			return true
		}
	}
	return false
}

func TestMinStepsDrawsMoreRunsUntilMet(t *testing.T) {
	ft := &fakeT{}
	run(ft, counterLaw(1000), WithRuns(2), WithMaxLen(3), WithBaseSeed(9), WithMinSteps(25))
	if len(ft.errs) != 0 {
		t.Fatalf("a short run count must be extended to reach MinSteps: %v", ft.errs)
	}
	if hasLog(ft, " 2 sequences,") {
		t.Errorf("no extra runs were drawn: %v", ft.logs)
	}
}
