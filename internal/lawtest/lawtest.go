// Package lawtest is a tiny stateful-property-test runner for the repository's
// law tests. A Law builds a fresh system from a seeded RNG, then random
// sequences of Actions are applied to it while invariants are checked after
// every step. A failing sequence is shrunk to a minimal one and reported with
// its seed and an exact replay command.
//
// Every action call gets its own RNG seeded from a per-step sub-seed, so a
// sequence can be replayed with steps removed and still behave identically.
// Environment variables: LAW_SEED=<n> replays the single sequence with that
// seed; LAW_RUNS=<n> sets the number of sequences; LAW_RANDOM=1 picks a fresh
// base seed and logs it.
//
// The package is for tests only: non-test code must not import it.
package lawtest

import (
	"errors"
	"fmt"
	"math/rand"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	// DefaultRuns is the number of independent sequences per law.
	DefaultRuns = 200
	// DefaultMaxLen is the longest sequence generated.
	DefaultMaxLen = 40
	// DefaultBaseSeed is the base seed used unless overridden, so CI is deterministic.
	DefaultBaseSeed int64 = 0x5EED

	// goldenGamma spreads per-run seeds across the seed space (splitmix64).
	goldenGamma uint64 = 0x9E3779B97F4A7C15
)

// ErrSkip is returned (possibly wrapped) by an Action that does not apply in
// the current state. A skipped call is neither a failure nor a step, and it
// must leave the system unchanged.
var ErrSkip = errors.New("lawtest: action skipped")

// Action is one operation a law may apply to the system under test.
type Action[S any] struct {
	// Name identifies the action in call-count logs.
	Name string
	// Weight is the relative chance of being picked; it must be positive.
	Weight int
	// Run applies the action and returns a description of the call made,
	// with its arguments, for the failure report. It must draw all randomness
	// from r. Returning ErrSkip marks the call as not applicable.
	Run func(s S, r *rand.Rand) (string, error)
}

// Law describes the behaviour to protect.
type Law[S any] struct {
	// Name labels the law in the failure report.
	Name string
	// Setup builds a fresh system under test from r.
	Setup func(r *rand.Rand) S
	// Actions are the operations applied at random.
	Actions []Action[S]
	// Invariants are checked after setup and after every step.
	Invariants []func(s S) error
	// CheckFinal, if set, is checked once after the last step.
	CheckFinal func(s S) error
}

// Option customises Run.
type Option func(*config)

type config struct {
	runs, maxLen, minSteps int
	baseSeed               int64
}

// WithRuns sets the number of sequences (LAW_RUNS overrides it).
func WithRuns(n int) Option { return func(c *config) { c.runs = n } }

// WithMaxLen sets the longest sequence length.
func WithMaxLen(n int) Option { return func(c *config) { c.maxLen = n } }

// WithBaseSeed sets the base seed the per-sequence seeds derive from
// (LAW_RANDOM=1 overrides it).
func WithBaseSeed(seed int64) Option { return func(c *config) { c.baseSeed = seed } }

// WithMinSteps fails the law if fewer than n steps ran in total, so a law
// whose actions all skip cannot pass vacuously.
func WithMinSteps(n int) Option { return func(c *config) { c.minSteps = n } }

// Pick returns a uniformly random element of xs. It panics if xs is empty;
// guard with ErrSkip.
func Pick[T any](r *rand.Rand, xs []T) T { return xs[r.Intn(len(xs))] }

// Chance reports true with probability p.
func Chance(r *rand.Rand, p float64) bool { return r.Float64() < p }

// tb is the part of *testing.T the runner uses; tests of the runner fake it.
type tb interface {
	Helper()
	Name() string
	Logf(format string, args ...any)
	Errorf(format string, args ...any)
	Fatalf(format string, args ...any)
}

// Run applies law to N independent random sequences and fails t with a shrunk,
// replayable report on the first violation.
func Run[S any](t *testing.T, law Law[S], opts ...Option) {
	t.Helper()
	run(t, law, opts...)
}

// step is one planned action call: the action index and its private seed.
type step struct {
	action int
	seed   int64
}

// plan is a full sequence: the Setup seed plus its steps.
type plan struct {
	setupSeed int64
	steps     []step
}

// outcome is the result of executing a plan.
type outcome struct {
	ran     []step   // non-skipped steps executed, up to and including the failing one
	descs   []string // descriptions of ran
	err     error    // nil when the plan passed
	where   string   // where err arose
	counts  []int    // per-action executed calls
	skipped []int    // per-action skipped calls
}

func run[S any](t tb, law Law[S], opts ...Option) {
	t.Helper()
	cfg := config{runs: DefaultRuns, maxLen: DefaultMaxLen, baseSeed: DefaultBaseSeed}
	for _, o := range opts {
		o(&cfg)
	}
	if v, ok := envInt(t, "LAW_RUNS"); ok {
		cfg.runs = int(v)
	}
	if os.Getenv("LAW_RANDOM") == "1" {
		cfg.baseSeed = time.Now().UnixNano()
		t.Logf("lawtest: LAW_RANDOM base seed %d", cfg.baseSeed)
	}
	if law.Setup == nil || len(law.Actions) == 0 {
		t.Fatalf("lawtest: law %q needs a Setup and at least one Action", law.Name)
		return
	}
	for _, a := range law.Actions {
		if a.Weight <= 0 || a.Run == nil {
			t.Fatalf("lawtest: law %q action %q needs a positive Weight and a Run", law.Name, a.Name)
			return
		}
	}
	if cfg.runs < 1 || cfg.maxLen < 1 {
		t.Fatalf("lawtest: law %q needs runs >= 1 and max length >= 1", law.Name)
		return
	}

	seeds := make([]int64, cfg.runs)
	for i := range seeds {
		seeds[i] = deriveSeed(cfg.baseSeed, i)
	}
	if v, ok := envInt(t, "LAW_SEED"); ok {
		seeds = []int64{v}
	}

	counts := make([]int, len(law.Actions))
	skips := make([]int, len(law.Actions))
	total := 0
	// Short sequences can leave a fixed number of runs just under minSteps, so
	// more runs are drawn (up to ten times as many) until the guard is met. A
	// replay of one seed is never extended.
	_, replay := envInt(t, "LAW_SEED")
	for i := 0; i < len(seeds) || (!replay && total < cfg.minSteps && i < 10*cfg.runs); i++ {
		if i >= len(seeds) {
			seeds = append(seeds, deriveSeed(cfg.baseSeed, i))
		}
		seed := seeds[i]
		p := generate(law, seed, cfg.maxLen)
		out := execute(law, p)
		if out.err != nil {
			report(t, law, seed, p, out)
			return
		}
		total += len(out.ran)
		for i := range counts {
			counts[i] += out.counts[i]
			skips[i] += out.skipped[i]
		}
	}
	for i, a := range law.Actions {
		t.Logf("lawtest: %s: %d calls, %d skipped", a.Name, counts[i], skips[i])
	}
	t.Logf("lawtest: %d sequences, %d steps", len(seeds), total)
	if total < cfg.minSteps {
		t.Errorf("lawtest: law %q is vacuous: %d steps ran, want at least %d", law.Name, total, cfg.minSteps)
	}
}

// envInt reads an integer environment variable, failing t on a malformed value.
func envInt(t tb, name string) (int64, bool) {
	s := os.Getenv(name)
	if s == "" {
		return 0, false
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		t.Fatalf("lawtest: %s=%q is not an integer", name, s)
		return 0, false
	}
	return v, true
}

// deriveSeed gives run i of a law its own seed (splitmix64 of base and i).
func deriveSeed(base int64, i int) int64 {
	z := uint64(base) + uint64(i+1)*goldenGamma
	z = (z ^ z>>30) * 0xBF58476D1CE4E5B9
	z = (z ^ z>>27) * 0x94D049BB133111EB
	return int64(z ^ z>>31)
}

// generate builds the plan for a sequence seed: same seed, same plan.
func generate[S any](law Law[S], seed int64, maxLen int) plan {
	r := rand.New(rand.NewSource(seed))
	p := plan{setupSeed: r.Int63()}
	totalWeight := 0
	for _, a := range law.Actions {
		totalWeight += a.Weight
	}
	n := 1 + r.Intn(maxLen)
	for range n {
		w := r.Intn(totalWeight)
		idx := 0
		for w >= law.Actions[idx].Weight {
			w -= law.Actions[idx].Weight
			idx++
		}
		p.steps = append(p.steps, step{action: idx, seed: r.Int63()})
	}
	return p
}

// execute builds a fresh system and applies the plan, stopping at the first failure.
func execute[S any](law Law[S], p plan) (out outcome) {
	out.counts = make([]int, len(law.Actions))
	out.skipped = make([]int, len(law.Actions))
	s := law.Setup(rand.New(rand.NewSource(p.setupSeed)))
	if err := check(law, s); err != nil {
		out.err, out.where = err, "after Setup"
		return out
	}
	for _, st := range p.steps {
		a := law.Actions[st.action]
		desc, err := call(a, s, st.seed)
		if errors.Is(err, ErrSkip) {
			out.skipped[st.action]++
			continue
		}
		out.counts[st.action]++
		out.ran = append(out.ran, st)
		if desc == "" {
			desc = a.Name
		}
		out.descs = append(out.descs, desc)
		if err != nil {
			out.err, out.where = err, "in "+a.Name
			return out
		}
		if err := check(law, s); err != nil {
			out.err, out.where = err, "after step "+strconv.Itoa(len(out.ran))
			return out
		}
	}
	if law.CheckFinal != nil {
		if err := law.CheckFinal(s); err != nil {
			out.err, out.where = err, "in CheckFinal"
		}
	}
	return out
}

// call runs one action, turning a panic into an error so it can be shrunk.
func call[S any](a Action[S], s S, seed int64) (desc string, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return a.Run(s, rand.New(rand.NewSource(seed)))
}

func check[S any](law Law[S], s S) error {
	for _, inv := range law.Invariants {
		if err := inv(s); err != nil {
			return err
		}
	}
	return nil
}

// shrink delta-debugs the failing plan: it drops chunks of steps (halving the
// chunk size), then single steps, keeping any candidate that still fails.
func shrink[S any](law Law[S], p plan, out outcome) (plan, outcome) {
	p.steps = out.ran
	for chunk := max(len(p.steps)/2, 1); ; {
		removed := false
		for i := 0; i+chunk <= len(p.steps); {
			cand := plan{setupSeed: p.setupSeed, steps: slices.Concat(p.steps[:i], p.steps[i+chunk:])}
			if o := execute(law, cand); o.err != nil {
				p.steps, out, removed = o.ran, o, true
				continue
			}
			i += chunk
		}
		if chunk > 1 {
			chunk /= 2
		} else if !removed {
			return p, out
		}
	}
}

func report[S any](t tb, law Law[S], seed int64, p plan, out outcome) {
	t.Helper()
	p, out = shrink(law, p, out)
	var b strings.Builder
	fmt.Fprintf(&b, "law %q failed\nseed: %d\nminimal sequence (%d steps):\n", law.Name, seed, len(out.ran))
	for i, d := range out.descs {
		fmt.Fprintf(&b, "  %d. %s\n", i+1, d)
	}
	fmt.Fprintf(&b, "error (%s): %v\nreplay: LAW_SEED=%d go test -run '%s' -count=1 .\n", out.where, out.err, seed, runPattern(t.Name()))
	t.Errorf("\n%s", b.String())
}

// runPattern turns a test name into an anchored -run pattern, one anchor per level.
func runPattern(name string) string {
	parts := strings.Split(name, "/")
	for i, p := range parts {
		parts[i] = "^" + regexp.QuoteMeta(p) + "$"
	}
	return strings.Join(parts, "/")
}
